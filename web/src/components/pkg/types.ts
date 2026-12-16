/** State for the bottom command-output log panel (mirror apply / update / save). */
export interface CommandLogState {
  title: string;
  ok: boolean;
  text: string;
  durationMs?: number;
  ts: number;
}