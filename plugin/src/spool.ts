import { appendFile, mkdir, readFile, rename, rm } from "node:fs/promises";
import { join } from "node:path";

// Disk buffer for requests that could not reach the daemon (restart windows).
// Entries replay FIFO on the next successful request; nothing is silently
// dropped while the file has capacity.
const spoolName = "plugin-spool.jsonl";
const spoolLimit = 500;

export interface SpoolEntry {
  method: string;
  path: string;
  body?: unknown;
  queued_at: number;
}

function spoolPath(home: string): string {
  return join(home, spoolName);
}

export async function spoolPush(home: string, entry: SpoolEntry): Promise<void> {
  try {
    await mkdir(home, { recursive: true });
    await appendFile(spoolPath(home), JSON.stringify(entry) + "\n", "utf8");
  } catch {
    // Spooling is best-effort; the caller already fails open.
  }
}

export async function spoolDrain(home: string): Promise<SpoolEntry[]> {
  let raw: string;
  try {
    raw = await readFile(spoolPath(home), "utf8");
  } catch {
    return [];
  }
  const entries: SpoolEntry[] = [];
  for (const line of raw.split("\n")) {
    if (!line.trim()) continue;
    try {
      entries.push(JSON.parse(line) as SpoolEntry);
    } catch {
      // Skip a corrupted line; the rest of the file stays usable.
    }
    if (entries.length >= spoolLimit) break;
  }
  return entries;
}

export async function spoolReplace(home: string, entries: SpoolEntry[]): Promise<void> {
  const path = spoolPath(home);
  if (entries.length === 0) {
    await rm(path, { force: true });
    return;
  }
  const tmp = path + ".tmp";
  await writeEntries(tmp, entries);
  await rename(tmp, path);
}

async function writeEntries(path: string, entries: SpoolEntry[]): Promise<void> {
  const lines = entries.map((entry) => JSON.stringify(entry)).join("\n") + "\n";
  await rm(path, { force: true });
  await appendFile(path, lines, "utf8");
}
