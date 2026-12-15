import { describe, expect, it } from 'vitest';
import { formatPrizeDeadline } from './survivors';

describe('Survivor prize deadline', () => {
  it('formats a deadline with its time zone without throwing', () => {
    const result = formatPrizeDeadline(new Date('2026-12-21T03:00:00Z'));
    expect(result).toContain('2026');
  });
});
