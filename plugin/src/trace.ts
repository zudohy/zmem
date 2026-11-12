import { appendFileSync, mkdirSync } from "node:fs";
import { dirname, join } from "node:path";
import { memoryHome } from "./runtime";

let tracePath = process.env.MEMORY_TRACE_PATH?.trim() || "";

export function configureTrace(home = memoryHome()): void {
  tracePath = process.env.MEMORY_TRACE_PATH?.trim() || join(home, "plugin-trace.jsonl");
}

export function pluginTrace(
  event: string,
  fields: Record<string, unknown> = {},
): void {
  if (!tracePath) return;
  try {
    mkdirSync(dirname(tracePath), { recursive: true });
    appendFileSync(
      tracePath,
      `${JSON.stringify({
        ts: new Date().toISOString(),
        pid: process.pid,
        event,
        ...fields,
      })}\n`,
    );
  } catch {
    return;
  }
}
