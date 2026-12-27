// The end of a recording pause set in Kerberos Hub, as the Agent reports it:
// "17:30", with the date in front when it is later than midnight tonight.
// Empty when the Agent records. The Agent decides when a pause is over, on its
// own clock: the clock of the browser can be different.
export default function recordingPausedUntil(
  recordingState,
  language,
  now = new Date()
) {
  const { state, until } = recordingState || {};
  if (state !== 'no_recording' || !until) {
    return '';
  }

  const end = new Date(until * 1000);
  const midnight = new Date(
    now.getFullYear(),
    now.getMonth(),
    now.getDate() + 1
  );
  return new Intl.DateTimeFormat(language || 'en', {
    ...(end > midnight ? { day: 'numeric', month: 'short' } : {}),
    hour: '2-digit',
    minute: '2-digit',
    hourCycle: 'h23',
  }).format(end);
}
