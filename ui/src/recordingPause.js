// The end of a recording pause set in Kerberos Hub, as the Agent reports it:
// "17:30", with the date in front when it is later than midnight tonight.
// Empty when the Agent records. The Agent decides when a pause is over, on its
// own clock: the clock of the browser can be different.
export default function recordingPausedUntil(state, lang, now = new Date()) {
  if (!state || state.state !== 'no_recording' || !state.until) {
    return '';
  }

  const end = new Date(state.until * 1000);
  const midnight = new Date(now);
  midnight.setHours(24, 0, 0, 0);
  return new Intl.DateTimeFormat(lang || 'en', {
    ...(end > midnight ? { day: 'numeric', month: 'short' } : {}),
    hour: '2-digit',
    minute: '2-digit',
    hourCycle: 'h23',
  }).format(end);
}
