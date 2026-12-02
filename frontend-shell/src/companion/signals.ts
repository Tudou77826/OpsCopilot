export type CompanionSignal =
  | { type: 'thinking'; text?: string }
  | { type: 'happy'; text?: string; durationMs?: number }
  | { type: 'alert'; text?: string; durationMs?: number }
  | { type: 'idle' };

const EVENT_NAME = 'opscopilot:companion-signal';

export function emitCompanionSignal(signal: CompanionSignal): void {
  if (typeof window === 'undefined') return;
  window.dispatchEvent(new CustomEvent<CompanionSignal>(EVENT_NAME, { detail: signal }));
}

export function subscribeCompanionSignals(handler: (signal: CompanionSignal) => void): () => void {
  if (typeof window === 'undefined') return () => {};
  const listener = (event: Event) => {
    const detail = (event as CustomEvent<CompanionSignal>).detail;
    if (detail) handler(detail);
  };
  window.addEventListener(EVENT_NAME, listener);
  return () => window.removeEventListener(EVENT_NAME, listener);
}
