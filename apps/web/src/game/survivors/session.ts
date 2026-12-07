import {
  globeViewAtSpawn,
  OPENING_CAMERA,
  type GlobeView,
} from './openingCamera';
import { DEATH_RESULTS_DELAY } from './deathCamera';
import { FollowOrbit } from './followCamera';
import { pointAt, vec3 } from './sphere';
import { ENEMY_TELEGRAPHS } from './renderFrame';
import { DEFAULT_HERO, HEROES, WEAPONS, type HeroId } from './content';
import {
  applyOffer,
  chooseOffer,
  closeSupply,
  createRun,
  spawnEnemy,
  offsetPoint,
  rerollOffers,
  runEvent,
  SIM_HZ,
  tick,
  type MoveInput,
  type Run,
} from './sim';

import type { UseSignTypedDataArgs } from '@starknetfoundation/starknet-start-react';
import { savePendingRun, submitPendingRun, type PendingRun } from './guest';
import {
  api,
  ApiError,
  type SurvivorFinish,
  type SurvivorTicket,
} from '../services/api';
import { ClipPlayer, clipPlaysBack, type DeathClip } from './clip';
import {
  rankedRun,
  RankedReplay,
  MAX_RANKED_TICKS,
  rerollAction,
  supplyAction,
} from './rankedReplay';

export const SURVIVE_PARAM = 'survive';
/** `?watch=<run id>` plays that run's death clip. */
export const WATCH_PARAM = 'watch';
/** `&hero=trooper` plays the pre-class Sector Trooper, for comparison. */
export const HERO_PARAM = 'hero';

function heroFrom(params: URLSearchParams): HeroId {
  const value = params.get(HERO_PARAM);
  return value && value in HEROES ? (value as HeroId) : DEFAULT_HERO;
}

/** The hero the page asks for; a run started now plays it. */
export function currentHero(): HeroId {
  return heroFrom(new URLSearchParams(location.search));
}

/** `/play?survive=1` turns the Core into a Core Survivors run. */
export function isSurviveMode(params: URLSearchParams) {
  const value = params.get(SURVIVE_PARAM);
  return value !== null && value !== '0' && value !== 'false';
}

const STEP = 1 / SIM_HZ;
/** How often the results screen asks whether a queued run is verified. */
const VERIFY_POLL_MS = 4000;
/** The HUD re-renders at this rate; the scene reads the run every frame. */
const HUD_INTERVAL = 0.1;

/**
 * One run shared by the 3D scene, which advances it, and the HUD, which
 * subscribes to a throttled version counter.
 */
/** Whose clip is playing: the viewer's own run, a named player's, or unknown. */
export type ClipPlayerName = { own: true } | { name: string } | null;

export class SurvivorsSession {
  run: Run | null = null;
  orbitalStrikePreview = false;
  // Armed only by the lobby after the API issues an anonymous run ticket.
  ticket: SurvivorTicket | null = null;
  replay: RankedReplay | null = null;
  /**
   * The death clip being watched, and whose run it is. While it is set, every
   * start plays the clip instead of a new run.
   */
  watching: { clip: DeathClip; player: ClipPlayerName } | null = null;
  private clipPlayer: ClipPlayer | null = null;
  scoreResult:
    | (SurvivorFinish & { wallet: string })
    | { verifying: true; wallet: string }
    | { error: string; wallet: string; retryable: boolean }
    | null = null;
  submitting = false;
  /** Failed submissions in a row, which space out automatic retries. */
  failures = 0;

  async submitScore(
    wallet: string,
    sign: (data: UseSignTypedDataArgs) => Promise<string[]>,
    walletId?: string | null
  ) {
    const replay = this.replay,
      ticket = this.ticket;
    if (
      !wallet ||
      !ticket ||
      !replay ||
      this.submitting ||
      (this.scoreResult && !('error' in this.scoreResult)) ||
      (this.run?.status !== 'fallen' && !this.atRankedLimit)
    )
      return;
    this.submitting = true;
    // A failed attempt's message stays on screen while this one runs.
    this.notify();
    const pending = savePendingRun(
      ticket.token,
      replay.data(),
      wallet,
      walletId
    );
    let authorized = false;
    try {
      // The API already holds a run it queued, so no new signature is needed.
      if (!pending.accepted) await api.authorizeSurvivor(wallet, sign);
      authorized = true;
      const outcome = await submitPendingRun(pending);
      if (replay === this.replay) {
        this.failures = 0;
        if (outcome === 'verifying') {
          this.scoreResult = { verifying: true, wallet };
          void this.followVerification(pending, replay, wallet);
        } else this.scoreResult = { ...outcome, wallet };
      }
    } catch (reason) {
      if (replay === this.replay) {
        this.failures++;
        this.scoreResult = this.failure(reason, wallet, authorized);
      }
    } finally {
      if (replay === this.replay) {
        this.submitting = false;
        this.notify();
      }
    }
  }

  private failure(reason: unknown, wallet: string, authorized: boolean) {
    return {
      wallet,
      retryable:
        authorized &&
        (!(reason instanceof ApiError) ||
          reason.status >= 500 ||
          reason.status === 429),
      error:
        reason instanceof Error ? reason.message : 'Could not record this run.',
    };
  }

  /**
   * Check on a run the API queued until it is recorded or rejected. Checking
   * needs no wallet session, so a long verification can outlast one.
   */
  private async followVerification(
    pending: PendingRun,
    replay: RankedReplay,
    wallet: string
  ) {
    let delay = VERIFY_POLL_MS;
    while (replay === this.replay) {
      await new Promise((resolve) => setTimeout(resolve, delay));
      if (replay !== this.replay) return;
      try {
        const outcome = await submitPendingRun(pending);
        if (replay !== this.replay) return;
        if (outcome === 'verifying') {
          delay = VERIFY_POLL_MS;
          continue;
        }
        this.scoreResult = { ...outcome, wallet };
      } catch (reason) {
        if (replay !== this.replay) return;
        const failure = this.failure(reason, wallet, true);
        // A dropped connection only slows the checks down.
        if (failure.retryable && !(reason instanceof ApiError)) {
          delay = Math.min(delay * 2, 30_000);
          continue;
        }
        this.scoreResult = failure;
      }
      this.notify();
      return;
    }
  }

  get atRankedLimit() {
    return this.replay?.ticks === MAX_RANKED_TICKS;
  }
  /** Held movement keys, as `KeyboardEvent.code`. */
  readonly keys = new Set<string>();
  /** Touch or mouse joystick, −1…1 on each axis (screen y points down). */
  readonly stick = { x: 0, y: 0 };
  readonly cameraOrbit = new FollowOrbit();
  private readonly input: MoveInput = { x: 0, y: 0 };
  paused = false;
  opening = false;
  globeView?: GlobeView;
  /** The original globe stays on screen while the hero is loading and falling. */
  surfaceActive = () =>
    !!this.run && (!this.opening || this.openingAge >= OPENING_CAMERA.impact);
  /** Seconds of idle animation played before combat (including a shortened intro). */
  openingAge = 0;
  /** Fraction of a tick since the last one, for interpolation. */
  alpha = 0;
  private accumulator = 0;
  private sinceNotify = 0;
  private version = 0;
  private readonly listeners = new Set<() => void>();

  start(
    groundRadius: number,
    seed = Math.floor(Math.random() * 2 ** 31),
    globeView = this.globeView
  ) {
    this.cameraOrbit.reset();
    this.clipPlayer = null;
    if (this.watching) return this.startClip(this.watching.clip, globeView);
    const params = new URLSearchParams(location.search);
    const ranked = this.ticket;
    this.submitting = false;
    this.scoreResult = null;
    this.failures = 0;
    this.replay = ranked ? new RankedReplay() : null;
    const preview =
      !ranked && import.meta.env.DEV ? params.get('survivePreview') : null;
    this.orbitalStrikePreview = preview === 'orbital-strike';
    this.run = ranked
      ? rankedRun(ranked.seed)
      : createRun(seed, groundRadius, currentHero(), {
          landing: globeView,
          kiteWall: preview === 'kite-wall',
        });
    this.globeView =
      ranked && globeView
        ? globeViewAtSpawn(globeView.eye.length(), this.run.player)
        : globeView;
    if (
      preview === 'saber' ||
      preview === 'saber-range' ||
      preview === 'saber-gun'
    ) {
      const run = this.run;
      run.spawnCredit = -1e6;
      run.eventIndex = 1000;
      run.player.hp = run.player.maxHp = 10000;
      if (preview === 'saber-gun')
        applyOffer(run, { kind: 'weapon', id: 'bolts', isNew: true });
      // A stationary pair makes strike timing and range upgrades easy to compare.
      if (preview === 'saber-range') {
        run.weapons[0].level = 4;
        run.player.area = 1.5;
      }
      for (const side of [-1, 1]) {
        const direction = vec3(
          run.right.x * side,
          run.right.y * side,
          run.right.z * side
        );
        const enemy = spawnEnemy(
          run,
          'bulwark',
          pointAt(
            vec3(),
            run.player.n,
            direction,
            (preview === 'saber-range' ? 1.15 : 0.65) / groundRadius
          )
        );
        enemy.hp = enemy.maxHp = 1e6;
        enemy.speed = 0;
        enemy.cooldown = 1e6;
      }
      run.banner = {
        title:
          preview === 'saber-gun'
            ? 'Saber + Bolt Caster drill'
            : preview === 'saber'
              ? 'Single-saber drill'
              : 'Upgraded saber reach',
        detail:
          'Move to test running attacks. The cyan edge marks slash reach.',
        tone: 'good',
        age: 0,
      };
    }
    if (preview === 'orbital-strike') {
      const run = this.run;
      run.weapons = [];
      applyOffer(run, { kind: 'weapon', id: 'strike', isNew: true });
      run.spawnCredit = -1e6;
      run.eventIndex = 1000;
      for (let i = 0; i < 7; i++) {
        const angle = (i * Math.PI) / 3;
        const ring = i === 0 ? 0 : 0.49;
        const n = offsetPoint(
          run,
          run.player.forward,
          1.3 + ring * Math.cos(angle),
          ring * Math.sin(angle)
        );
        const target = spawnEnemy(run, 'mite', n);
        target.speed = 0;
        target.hp = target.maxHp = 1e6;
      }
    }
    if (preview === 'volt') {
      const run = this.run;
      run.weapons = [];
      run.spawnCredit = -1e6;
      run.eventIndex = 1000;
      run.player.hp = run.player.maxHp = 10000;
      spawnEnemy(
        run,
        'volt',
        pointAt(vec3(), run.player.n, run.player.forward, 1.4 / groundRadius)
      );
      run.banner = {
        title: 'Volt Mite lunge drill',
        detail: 'Watch the carets fill, then dodge the red Mite’s lunge.',
        tone: 'danger',
        age: 0,
      };
    }
    if (preview === 'seeker') {
      const run = this.run;
      run.weapons = [];
      run.spawnCredit = -1e6;
      run.eventIndex = 1000;
      run.player.hp = run.player.maxHp = 10000;
      const enemy = spawnEnemy(
        run,
        'seeker',
        pointAt(vec3(), run.player.n, run.player.forward, 2.8 / groundRadius)
      );
      enemy.cooldown = 2;
      run.banner = {
        title: 'Seeker charge drill',
        detail:
          'Dodge the marked lane. Watch the crouch, bounding charge, and recovery. Weapons are disabled.',
        tone: 'danger',
        age: 0,
      };
    }
    if (preview === 'saber-death') {
      const run = this.run;
      run.spawnCredit = -1e6;
      run.eventIndex = 1000;
      run.player.hp = 1;
      run.player.invulnerable = 1.2;
      // Aegis would take the hit; leave it broken so the fall comes at once.
      if (run.player.aegis) {
        run.player.aegis.segments = 0;
        run.player.aegis.delay = Infinity;
      }
      run.weapons[0].cooldown = 10;
      const enemy = spawnEnemy(run, 'mite', { ...run.player.n });
      enemy.speed = 0;
      enemy.hp = enemy.maxHp = 1000;
      // A nearby spectator verifies that only the overlapping enemy fades.
      const spectator = spawnEnemy(
        run,
        'mite',
        pointAt(vec3(), run.player.n, run.right, 1.1 / groundRadius)
      );
      spectator.speed = 0;
      spectator.hp = spectator.maxHp = 1000;
    }
    // Local animation/combat drill; ordinary runs and production ignore this.
    if (
      !ranked &&
      import.meta.env.DEV &&
      new URLSearchParams(location.search).get('survivePreview') === 'bulwark'
    ) {
      this.run.weapons = [];
      this.run.spawnCredit = -1e6;
      this.run.eventIndex = 1000;
      const enemy = spawnEnemy(
        this.run,
        'bulwark',
        pointAt(
          vec3(),
          this.run.player.n,
          this.run.player.forward,
          0.8 / groundRadius
        )
      );
      enemy.cooldown = 4;
      this.run.banner = {
        title: 'Bulwark drill',
        detail: `${ENEMY_TELEGRAPHS ? 'Sidestep the orange lane' : 'Sidestep the shield thrust'}. Weapons are disabled in this local preview.`,
        tone: 'danger',
        age: 0,
      };
    }
    if (
      !ranked &&
      import.meta.env.DEV &&
      new URLSearchParams(location.search).get('survivePreview') === 'warden'
    ) {
      const run = this.run;
      run.weapons = [];
      run.spawnCredit = -1e6;
      run.eventIndex = 1000;
      const enemy = spawnEnemy(
        run,
        'warden',
        offsetPoint(run, run.player.forward, 2.15, 0.45)
      );
      enemy.cooldown = 3;
      enemy.cooldown2 = 6;
      enemy.cooldown3 = 1e9;
      run.banner = {
        title: 'Warden drill',
        detail:
          'Dodge the marked staff slam and bolt rings. Move away to see him run. Weapons are disabled.',
        tone: 'danger',
        age: 0,
      };
    }
    if (
      !ranked &&
      import.meta.env.DEV &&
      [
        'mite-defeat',
        'lancer-defeat',
        'bulwark-defeat',
        'warden-defeat',
        'seeker-defeat',
      ].includes(
        new URLSearchParams(location.search).get('survivePreview') ?? ''
      )
    ) {
      const run = this.run;
      run.spawnCredit = -1e6;
      run.eventIndex = 1000;
      const preview = new URLSearchParams(location.search).get(
        'survivePreview'
      );
      const kind =
        preview === 'seeker-defeat'
          ? 'seeker'
          : preview === 'warden-defeat'
            ? 'warden'
            : preview === 'bulwark-defeat'
              ? 'bulwark'
              : preview === 'lancer-defeat'
                ? 'lancer'
                : 'mite';
      const spawn = () => {
        const enemy = spawnEnemy(
          run,
          kind,
          pointAt(vec3(), run.player.n, run.right, 0.6 / groundRadius)
        );
        enemy.hp = 1;
        enemy.cooldown = 1e9;
        enemy.speed = 0;
        run.weapons[0].cooldown = 0;
        // Keep the visual drill running without opening upgrade choices.
        run.timers.push({
          at: run.time + 0.1,
          run: () => {
            run.gems = [];
            run.items = [];
            run.player.xp = 0;
          },
        });
        run.timers.push({ at: run.time + 3, run: spawn });
      };
      run.timers.push({ at: 1, run: spawn });
      run.banner = {
        title: `${kind[0].toUpperCase() + kind.slice(1)} defeat preview`,
        detail:
          'The blade drops a unit every few seconds. You can walk through its remains.',
        tone: 'good',
        age: 0,
      };
    }
    this.paused = false;
    this.openingAge = 0;
    this.opening = !globalThis.matchMedia?.('(prefers-reduced-motion: reduce)')
      .matches;
    this.keys.clear();
    this.stick.x = this.stick.y = 0;
    this.accumulator = 0;
    this.alpha = 0;
    this.notify();
  }

  /** Show a death clip on the Core. It has no opening and takes no input. */
  private startClip(clip: DeathClip, globeView?: GlobeView) {
    this.submitting = false;
    this.scoreResult = null;
    this.replay = null;
    this.orbitalStrikePreview = false;
    this.clipPlayer = new ClipPlayer(clip);
    this.run = this.clipPlayer.run;
    this.globeView = globeView;
    this.paused = false;
    this.opening = false;
    this.openingAge = 0;
    this.keys.clear();
    this.stick.x = this.stick.y = 0;
    this.accumulator = 0;
    this.alpha = 0;
    this.notify();
  }

  /**
   * Fetch a run's death clip and get it ready for the Core. Fails when this
   * version of the game would not play it out as recorded.
   */
  async loadClip(run: number, player: ClipPlayerName) {
    const clip = await api.getSurvivorClip(run);
    if (!clipPlaysBack(clip))
      throw new Error(
        'This death replay was recorded on an earlier version of the game.'
      );
    this.ticket = null;
    this.watching = { clip, player };
  }

  /** Whether the Core is showing a death clip rather than a live run. */
  get watchingClip() {
    return this.clipPlayer !== null;
  }

  skipOpening() {
    if (!this.opening) return;
    this.opening = false;
    this.notify();
  }

  setPreviewStrikeLevel(level: number) {
    const run = this.run;
    if (
      !this.orbitalStrikePreview ||
      !run ||
      !Number.isInteger(level) ||
      level < 1 ||
      level > WEAPONS.strike.levels.length
    )
      return;
    const strike = run.weapons.find((weapon) => weapon.id === 'strike');
    if (!strike || strike.level === level) return;
    strike.level = level;
    strike.cooldown = 0;
    run.effects = run.effects.filter((effect) => effect.kind !== 'strike');
    run.ripples.length = 0;
    this.notify();
  }

  setPaused(paused: boolean) {
    if (this.paused === paused) return;
    this.paused = paused;
    this.notify();
  }

  /** Advance by a frame's worth of real time at the fixed rate. */
  advance(delta: number) {
    const run = this.run;
    if (!run) return;
    if (run.status === 'fallen') {
      const previous = run.deathAge;
      const elapsed = Math.min(Math.max(delta, 0), 0.25);
      run.deathAge = Math.min(DEATH_RESULTS_DELAY, previous + elapsed);
      run.shake = Math.max(0, run.shake - elapsed);
      run.hurtFlash = Math.max(0, run.hurtFlash - elapsed);
      for (const effect of run.effects) effect.age += elapsed;
      run.effects = run.effects.filter((effect) => effect.age < effect.life);
      for (const text of run.texts) text.age += elapsed;
      run.texts = run.texts.filter((text) => text.age < 0.7);
      this.alpha = 1;
      if (previous < DEATH_RESULTS_DELAY && run.deathAge >= DEATH_RESULTS_DELAY)
        this.notify();
      return;
    }
    if (this.atRankedLimit || this.paused || run.status !== 'playing') {
      this.alpha = 1;
      return;
    }
    const clip = this.clipPlayer;
    if (!clip) this.readInput();
    const elapsed = Math.min(Math.max(delta, 0), 0.25);
    if (this.opening) {
      if (this.input.x !== 0 || this.input.y !== 0) this.skipOpening();
      else {
        const before = this.openingAge;
        this.openingAge = Math.min(
          OPENING_CAMERA.duration,
          this.openingAge + elapsed
        );
        if (
          before < OPENING_CAMERA.impact &&
          this.openingAge >= OPENING_CAMERA.impact
        ) {
          run.cues.push({
            id: 'strike',
            n: run.player.n,
            rate: 0.88,
            at: null,
          });
          this.notify();
        }
        if (this.openingAge >= OPENING_CAMERA.duration) this.skipOpening();
      }
      // Give the scene a frame at the follow camera to measure the spawn bounds.
      return;
    }
    this.accumulator += elapsed;
    let steps = 0;
    while (this.accumulator >= STEP && steps < 8) {
      if (clip) {
        if (!clip.step()) break;
      } else if (this.replay) this.replay.advance(run, this.input);
      else tick(run, STEP, this.input);
      this.accumulator -= STEP;
      steps++;
      if (run.status !== 'playing' || this.atRankedLimit) {
        this.accumulator = 0;
        this.notify();
        break;
      }
    }
    if (steps >= 8) this.accumulator = 0;
    this.alpha = Math.min(1, this.accumulator / STEP);
    this.sinceNotify += delta;
    if (this.sinceNotify >= HUD_INTERVAL) this.notify();
  }

  private readInput() {
    const held = (...codes: string[]) =>
      codes.some((code) => this.keys.has(code));
    let x = 0;
    let y = 0;
    if (held('KeyA', 'ArrowLeft')) x -= 1;
    if (held('KeyD', 'ArrowRight')) x += 1;
    if (held('KeyW', 'ArrowUp')) y += 1;
    if (held('KeyS', 'ArrowDown')) y -= 1;
    if (x === 0 && y === 0) {
      x = this.stick.x;
      y = -this.stick.y;
    }
    // Convert screen-relative steering into the transported simulation frame.
    const cos = Math.cos(this.cameraOrbit.yaw),
      sin = Math.sin(this.cameraOrbit.yaw);
    this.input.x = x * cos - y * sin;
    this.input.y = x * sin + y * cos;
  }

  choose(index: number) {
    if (!this.run) return;
    if (this.replay) this.replay.choose(this.run, index);
    else chooseOffer(this.run, index);
    this.notify();
  }

  reroll() {
    if (!this.run) return;
    if (this.replay) this.replay.choose(this.run, rerollAction);
    else rerollOffers(this.run);
    this.notify();
  }

  closeSupply() {
    if (!this.run) return;
    if (this.replay) this.replay.choose(this.run, supplyAction);
    else closeSupply(this.run);
    this.notify();
  }

  notify() {
    this.sinceNotify = 0;
    this.version++;
    for (const listener of this.listeners) listener();
  }

  subscribe = (listener: () => void) => {
    this.listeners.add(listener);
    return () => {
      this.listeners.delete(listener);
    };
  };

  getVersion = () => this.version;
}

export const survivorsSession = new SurvivorsSession();

// A handle for tuning runs from the console or a test driver; dev builds only.
if (import.meta.env.DEV)
  Object.assign(window, {
    __coreSurvivors: { session: survivorsSession, runEvent, applyOffer },
  });
