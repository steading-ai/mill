// How a session ended, in the wire's terms.
//
// `ProcessExit.status = -1` means the session never ran and `reason` says
// why; any other status is one the session actually reached. Keeping those
// apart is what lets the worker's retry policy do the right thing, so every
// path out of a turn comes through this file rather than building a
// ProcessExit inline.

import { create } from "@bufbuild/protobuf";

import { ExitReason, ProcessExitSchema, type ProcessExit } from "../gen/harness/v1/harness_pb.js";

// NEVER_RAN is the status that says no session reached a result.
export const NEVER_RAN = -1;

// neverRan is the exit for a session that was not started, or was stopped
// before it could produce one: `reason` carries the whole story.
export function neverRan(reason: ExitReason): ProcessExit {
  return create(ProcessExitSchema, { status: NEVER_RAN, reason });
}

// ran is the exit for a session that produced a result. `status` is 0 when
// the turn succeeded and non-zero when it failed. `reason` stays unspecified
// for an ordinary failure — a session that ran needs no reason beyond its
// status — except the one failure that does: every request the turn made
// refused by the upstream, which fromResult passes explicitly.
export function ran(status: number, signal = 0, reason: ExitReason = ExitReason.UNSPECIFIED): ProcessExit {
  return create(ProcessExitSchema, { status, signal, reason });
}

// stalled is the exit for a session the breaker stopped: it ended a turn
// with a background task that then went silent through every heartbeat, and
// the sidecar killed the task's processes and took the last working turn's
// words as the result (tasks.ts). The session ran, so the status is a
// failure's rather than "never ran"; the reason is what says the words were
// taken rather than offered.
export function stalled(): ProcessExit {
  return create(ProcessExitSchema, { status: 1, reason: ExitReason.STALLED });
}

// SdkOutcome is the part of the SDK's terminal result that decides the exit.
// The SDK emits exactly one result message per turn; `subtype` is "success"
// when the turn completed and names the failure otherwise, and `is_error`
// marks a successful-shaped result that carries an API error instead of an
// answer. `api_error_status` is set on that result whenever the error was
// the upstream's own answer to a request rather than something the SDK
// decided on its own — null for a request that got no response at all, or
// the HTTP status the upstream returned.
export interface SdkOutcome {
  subtype: string;
  is_error?: boolean;
  api_error_status?: number | null;
}

// upstreamRefused reports whether an outcome's api_error_status names an
// outage rather than a request the upstream actively rejected: no response
// at all, or a 5xx. A 4xx — a rate limit, a bad key, a malformed request —
// is the upstream answering, so it is left to the ordinary failed-turn path
// rather than mill's retry-without-evidence one.
function upstreamRefused(result: SdkOutcome): boolean {
  if (result.is_error !== true || result.api_error_status === undefined) {
    return false;
  }
  return result.api_error_status === null || result.api_error_status >= 500;
}

// fromResult maps the SDK's result message to an exit. Anything but a clean
// success is a session that ran and failed, which is a different thing from
// a session that never ran — except a turn every one of whose requests the
// upstream refused, which is an outage rather than the session's own work,
// and gets its own reason so retry policy can tell the two apart.
export function fromResult(result: SdkOutcome): ProcessExit {
  if (result.subtype === "success" && result.is_error !== true) {
    return ran(0);
  }
  if (upstreamRefused(result)) {
    return ran(1, 0, ExitReason.UPSTREAM_REFUSED);
  }
  return ran(1);
}

// ABORT_MESSAGE is what the SDK's iterator throws when the abort signal
// fires: cancellation is an exception, not a terminal result, so the
// sidecar recognises it and synthesises the record the wire needs.
// Observed in docs/spikes/sdk-sessions.md §Q5.
export const ABORT_MESSAGE = "Claude Code process aborted by user";

// isAbort says whether a thrown value is the SDK's cancellation. `aborted`
// is the sidecar's own record of having asked for one, which is the
// authority; the message is the fallback for an abort raised by anything
// else holding the signal.
export function isAbort(err: unknown, aborted: boolean): boolean {
  if (aborted) {
    return true;
  }
  if (err instanceof Error) {
    return err.name === "AbortError" || err.message.includes(ABORT_MESSAGE);
  }
  return false;
}

// isSessionInUse says whether a thrown value is the SDK refusing a Start
// because the session id already has a transcript. The harness writes the
// transcript, prompt first, as the session is created and before anything
// is streamed, so a first turn that died before its first event has left
// one behind; a second Start of that id is refused before any message, with
// the CLI's own words on its standard error:
// `Claude Code process exited with code 1. stderr: Error: Session ID <id> is
// already in use.` Observed in docs/spikes/sdk-sessions.md §Q7. The id is
// part of the match, so a refusal naming any other session is not this one.
export function isSessionInUse(err: unknown, sessionId: string): boolean {
  return err instanceof Error && err.message.includes(`Session ID ${sessionId} is already in use`);
}

// fromError maps a thrown turn to an exit. A throw before the SDK produced
// any message is a session that never started — the SDK rejecting a
// malformed session id lands here — so it is `refused`. A throw after the
// session was already talking is a session that ran and failed.
export function fromError(err: unknown, sawMessage: boolean, aborted: boolean): ProcessExit {
  if (isAbort(err, aborted)) {
    return neverRan(ExitReason.CANCELLED);
  }
  return sawMessage ? ran(1) : neverRan(ExitReason.REFUSED);
}

// describe renders a thrown value for the terminal's final message. The
// worker's log wants a sentence, not a stack.
export function describe(err: unknown): string {
  if (err instanceof Error) {
    return err.message;
  }
  return String(err);
}
