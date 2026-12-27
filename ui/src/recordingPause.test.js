/* eslint-env jest */
import recordingPausedUntil from './recordingPause';

const now = new Date(2027, 0, 5, 16, 30);
const at = (...args) => new Date(...args).getTime() / 1000;

describe('recordingPausedUntil', () => {
  it('is empty while the agent records', () => {
    expect(recordingPausedUntil(undefined, 'en', now)).toBe('');
    expect(recordingPausedUntil({ state: 'active' }, 'en', now)).toBe('');
  });

  it('trusts the Agent when the clock of the browser is ahead', () => {
    const until = at(2027, 0, 5, 16, 30);
    expect(
      recordingPausedUntil({ state: 'no_recording', until }, 'en', now)
    ).toBe('16:30');
  });

  it('shows the time, also for the end of the day', () => {
    const paused = (until) =>
      recordingPausedUntil({ state: 'no_recording', until }, 'en', now);
    expect(paused(at(2027, 0, 5, 17, 30))).toBe('17:30');
    expect(paused(at(2027, 0, 6, 0, 0))).toBe('00:00');
  });

  it('adds the date when it is after midnight', () => {
    const until = at(2027, 0, 6, 8, 0);
    const text = recordingPausedUntil(
      { state: 'no_recording', until },
      'en',
      now
    );
    expect(text).toContain('Jan 6');
    expect(text).toContain('08:00');
  });
});
