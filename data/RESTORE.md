# memory-core portable snapshot

This directory contains a private, portable snapshot of the local memory store.

```text
data/memory.db       SQLite database snapshot
data/manifest.json   snapshot manifest written by mem export
```

Snapshot at commit time:

```text
atoms:         156
active atoms:  155
memory events: 158
```

## Security boundary

This directory is intended for a **private repository only**.

It contains memory text, source events, claims, entities, and agent token hashes.

It does **not** contain:

```text
runtime.json
plaintext bearer tokens
daemon.pid
mem.lock
plugin trace files
```

Do not commit `runtime.json` or any generated token. They are machine-local
secrets.

## Restore on a new machine

1. Stop any running memory daemon.
2. Create the memory home if needed:

```powershell
New-Item -ItemType Directory -Force "$env:USERPROFILE\.memory-core" | Out-Null
```

3. Copy the database snapshot:

```powershell
Copy-Item ".\data\memory.db" "$env:USERPROFILE\.memory-core\memory.db" -Force
```

4. Restore authentication separately. `runtime.json` is deliberately not in
   this repository because it contains plaintext tokens. Either:

   - copy a trusted `runtime.json` from a secure backup, or
   - generate a new token and update the corresponding agent token hash in the
     database before starting the daemon.

   If the token hash and `runtime.json` token do not match, the daemon will
   return `401 authentication required`.

5. Start and verify:

```powershell
mem --home "$env:USERPROFILE\.memory-core" daemon start
mem --home "$env:USERPROFILE\.memory-core" --json doctor
mem --home "$env:USERPROFILE\.memory-core" --json list
```

Expected:

```text
status: ok
integrity: ok
atoms: 156
```

6. Configure the OpenCode plugin with the absolute plugin path, then restart
   the host so the plugin loads from the current source.
