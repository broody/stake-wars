package survivor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"sync"
	"time"
)

// The existing Fly Machine also serves Torii. Only one verifier runs at a time,
// at a lower CPU priority, and it never holds the SQLite connection while
// simulating.
const (
	maxReplayBytes = 224000 // two bytes per tick or menu choice, through one hour
	simulationHz   = 30
	maxTicks       = 60 * 60 * simulationHz
)

// The verifier gets a fixed allowance plus time for every simulated tick.
// Late-game ticks cost the most because the enemy crowd is at its largest.
// A 15-minute run took 22 seconds on a fast desktop core, so this budget
// leaves several times that for Fly's slower shared CPU. A full hour gets
// just under eight minutes.
const (
	verifyBaseBudget    = 30 * time.Second
	verifyBudgetPerTick = 4 * time.Millisecond
)

// errVerifierFailed marks a verifier run that ended without a verdict on the
// replay, such as a timeout or a crash. Unlike ErrReplay, it can be retried.
var errVerifierFailed = errors.New("the verifier did not finish")

var verifierSlot sync.Mutex

func verifyBudget(ticks int64) time.Duration {
	return verifyBaseBudget + time.Duration(ticks)*verifyBudgetPerTick
}

// replayTicks counts the movement steps in a replay and checks the limits
// that need no simulation. A replay that reports more ticks than the time
// since its ticket allows was sent faster than real time.
func replayTicks(replay []byte, elapsedMS int64) (int64, error) {
	if len(replay) < 2 || len(replay)%2 != 0 || len(replay) > maxReplayBytes {
		return 0, ErrReplay
	}
	var ticks int64
	for i := 0; i < len(replay); i += 2 {
		if replay[i] != 255 {
			ticks++
		}
	}
	if ticks == 0 || ticks > maxTicks || ticks*1000 > (elapsedMS+1000)*simulationHz {
		return 0, ErrReplay
	}
	return ticks, nil
}

func verifyReplay(ctx context.Context, seed uint32, replay []byte, elapsedMS int64) (RunResult, error) {
	ticks, err := replayTicks(replay, elapsedMS)
	if err != nil {
		return RunResult{}, err
	}
	verifierSlot.Lock()
	defer verifierSlot.Unlock()
	path := os.Getenv("SURVIVOR_VERIFIER_PATH")
	if path == "" {
		path = "generated/survivor-verifier.cjs"
	}
	budget := verifyBudget(ticks)
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", "--max-old-space-size=48", path, fmt.Sprint(seed))
	cmd.Env = []string{}
	cmd.Stdin = bytes.NewReader(replay)
	var stdout bytes.Buffer
	stderr := tailBuffer{limit: 2048}
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	started := time.Now()
	if err = cmd.Start(); err != nil {
		return RunResult{}, fmt.Errorf("%w: start: %v", errVerifierFailed, err)
	}
	lowerPriority(cmd.Process.Pid)
	err = cmd.Wait()
	elapsed := time.Since(started)
	// CPU time beside wall time shows whether a slow run was starved.
	var cpu time.Duration
	if cmd.ProcessState != nil {
		cpu = cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()
	}
	if err != nil {
		var status *exec.ExitError
		exitCode := -1
		if errors.As(err, &status) {
			exitCode = status.ExitCode()
		}
		timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
		slog.WarnContext(ctx, "Survivor verifier rejected or failed a run",
			"ticks", ticks, "elapsed", elapsed.Round(time.Millisecond), "cpu", cpu.Round(time.Millisecond),
			"budget", budget, "exitCode", exitCode, "timedOut", timedOut, "stderr", stderr.String())
		if exitCode == 2 && !timedOut {
			return RunResult{}, ErrReplay
		}
		if timedOut {
			return RunResult{}, fmt.Errorf("%w: no result within %s", errVerifierFailed, budget)
		}
		return RunResult{}, fmt.Errorf("%w: %v", errVerifierFailed, err)
	}
	slog.InfoContext(ctx, "Survivor verifier finished a run",
		"ticks", ticks, "elapsed", elapsed.Round(time.Millisecond), "cpu", cpu.Round(time.Millisecond), "budget", budget)
	result := RunResult{Destroyed: -1, DurationSeconds: -1}
	if err = json.Unmarshal(stdout.Bytes(), &result); err != nil || result.Destroyed < 0 ||
		result.DurationSeconds != int(ticks/simulationHz) || result.Upgrades == nil {
		return RunResult{}, fmt.Errorf("%w: invalid verifier result", errVerifierFailed)
	}
	return result, nil
}

// tailBuffer keeps the last bytes written to it, for logging a child's stderr.
type tailBuffer struct {
	limit int
	data  []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.data = append(b.data, p...)
	if len(b.data) > b.limit {
		b.data = b.data[len(b.data)-b.limit:]
	}
	return len(p), nil
}

func (b *tailBuffer) String() string { return string(b.data) }
