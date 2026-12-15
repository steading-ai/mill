// Q7: a Start that dies before its first event, then Start again with the same id.
// mill#90: the worker issues Start until the ledger has seen an event, so a
// first turn that died early is retried as Start with the same session id.
// What does the SDK say to that second Start, and does Resume recover the id?
//
// Two ways to die early, each on a fresh id:
//   init-abort  abort on the first message the SDK yields (its system init)
//   api-fail    the first request goes to a port nothing listens on
// then, for each: Start again (real API), then Resume (real API). Finally,
// resume-unknown resumes an id no process ever created.
//
// Run: pnpm exec tsx spikes/sdk/session-start-collision.ts

import { query } from "@anthropic-ai/claude-agent-sdk";
import { spawnSync } from "node:child_process";
import { randomUUID } from "node:crypto";
import { existsSync, readFileSync } from "node:fs";
import { homedir } from "node:os";
import { join } from "node:path";

const transcript = (id: string) =>
  join(homedir(), ".claude", "projects", process.cwd().replace(/[/.]/g, "-"), `${id}.jsonl`);

const FIRST_PROMPT = "Remember this codeword: QUINCE-31. Reply with just OK.";
const RESUME_PROMPT = "What codeword did I give you earlier in this conversation? Reply with just the codeword, or NONE if there was none.";

function onDisk(id: string) {
  const path = transcript(id);
  if (!existsSync(path)) return { exists: false };
  const lines = readFileSync(path, "utf8").trim().split("\n").filter(Boolean);
  return {
    exists: true,
    lines: lines.length,
    entries: lines.map((l) => {
      const e = JSON.parse(l);
      return { type: e.type, subtype: e.subtype, text: JSON.stringify(e.message?.content ?? e.content ?? null).slice(0, 120) };
    }),
  };
}

async function drive(label: string, options: Record<string, unknown>, prompt: string, abortOnFirst = false) {
  const ac = new AbortController();
  const stderr: string[] = [];
  const seen: string[] = [];
  const started = Date.now();
  const q = query({ prompt, options: { ...options, abortController: ac, allowedTools: [], maxTurns: 1, stderr: (s: string) => stderr.push(s) } as never });
  const guard = setTimeout(() => {
    console.log(JSON.stringify({ phase: label, event: "no result in 90s, aborting" }));
    ac.abort();
  }, 90_000);
  try {
    for await (const m of q) {
      seen.push(m.type + ((m as any).subtype ? `:${(m as any).subtype}` : ""));
      if (m.type === "assistant") {
        console.log(JSON.stringify({ phase: label, event: "assistant", content: JSON.stringify(m.message.content).slice(0, 300), error: (m as any).error }));
      }
      if (m.type === "result") {
        console.log(JSON.stringify({ phase: label, event: "result", subtype: m.subtype, is_error: m.is_error, api_error_status: (m as any).api_error_status, session_id: m.session_id, result: m.subtype === "success" ? m.result : undefined, errors: (m as any).errors }));
      }
      if (abortOnFirst && seen.length === 1) {
        console.log(JSON.stringify({ phase: label, event: "aborting on first message", first: seen[0] }));
        ac.abort();
      }
    }
    console.log(JSON.stringify({ phase: label, event: "iterator ended normally", messages: seen, ms: Date.now() - started }));
  } catch (e) {
    console.log(JSON.stringify({ phase: label, event: "iterator threw", name: (e as Error).name, message: (e as Error).message, messages: seen, ms: Date.now() - started }));
  } finally {
    clearTimeout(guard);
  }
  if (stderr.length > 0) console.log(JSON.stringify({ phase: label, event: "cli stderr", stderr: stderr.join("").slice(-1200) }));
}

const [mode, id] = [process.argv[2], process.argv[3]];
const dead = { ...process.env, ANTHROPIC_BASE_URL: "http://127.0.0.1:9", CLAUDE_CODE_MAX_RETRIES: "0" };

switch (mode) {
  case "init-abort":
    await drive(mode, { sessionId: id }, FIRST_PROMPT, true);
    break;
  case "api-fail":
    await drive(mode, { sessionId: id, env: dead }, FIRST_PROMPT);
    break;
  case "start-again":
    await drive(mode, { sessionId: id }, FIRST_PROMPT);
    break;
  case "resume":
    await drive(mode, { resume: id }, RESUME_PROMPT);
    break;
  default: {
    const tsx = new URL("../../node_modules/.bin/tsx", import.meta.url).pathname;
    const self = new URL(import.meta.url).pathname;
    const phase = (name: string, sid: string) => {
      console.log(`--- ${name} ${sid} ---`);
      const r = spawnSync(tsx, [self, name, sid], { stdio: "inherit" });
      console.log(JSON.stringify({ phase: name, exit: r.status, signal: r.signal, transcript: onDisk(sid) }));
    };
    for (const first of ["init-abort", "api-fail"]) {
      const sid = randomUUID();
      phase(first, sid);
      phase("start-again", sid);
      phase("resume", sid);
    }
    phase("resume", randomUUID());
  }
}
