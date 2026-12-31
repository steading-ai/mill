# Operator tools

What to run when a run misbehaves on the host, and what each answer means.
The same tools are one client with two framings: the CLI for a shell, `mill
mcp` for a session, exactly as `skift` and `skift mcp` are ([architecture.md](architecture.md)
§"One binary, two faces"). An operator in a Claude Code session and a thicket
agent asked to look are reading the same fields.

Two rules hold across all of them.

**Read tools return ledger data, never transcript content.** The ledger holds
evidence, sessions' identifiers, and usage — not what a model said
([ledger.md](ledger.md) §"What the ledger is and is not"). The one place a
session's own output surfaces is `mill logs`, which reads a file the redactor
already wrote.

**`run` is not among them.** It executes in the calling process and is local
to the mill's host and account. If the socket it dials belongs to a worker
running on a different host, it refuses rather than execute there under this
host's files and login, and names the worker's host instead. A session
elsewhere that wants work done files a skift node ([prd.md](prd.md) R-55),
or drives that worker's own `mill run` through `mill work` on its host. What
it does when it stops, and what its exit status means, is §run.

Every tool takes `--socket`; the readers take `--view`; the two `workspace`
subcommands take `--workspace-dir`, since the files they answer about are on
this host and not in the ledger. The `image` and `cache` subcommands take no
socket at all: they answer about subvolumes, lineages and a registry on this
host, and nothing in the ledger knows any of them. `doctor`, `cache` and
`image` read the configuration file (§Configuration) for the settings a
deployment keeps there, `--config` naming another.

| Tool | What it answers |
|---|---|
| `status` | What is live, and which step each run is on |
| `inspect <run>` | Every attempt at every step, and the evidence that closed it |
| `explain <run>` | Where one run is, and what it is waiting on |
| `logs <run>` | What the session on a step said, redacted |
| `history <run>` | What changed about a run, and when |
| `cost` | What a window of runs billed |
| `workflow list\|show` | What a run on this project would follow |
| `workflow push\|pull` | Store a workflow directory as a version; write a stored version back out |
| `workspace show <run>` | Where a run's files are, and what state they are in |
| `doctor` | Whether this host could work at all |
| `cancel <run>` | Stop a run's current step cleanly, leaving it resumable |
| `rerun <run> --from <step>` | Redo from a step, keeping the generation and the sessions |
| `workspace clean` | Remove the checkouts of runs that have ended |
| `image ls` | Which image subvolumes this host holds, from what, and when last booted |
| `image prune` | Evict image subvolumes: expired, then least recently booted under the watermarks |
| `image build-base` | Build the base image machines boot from, and with `--push` publish it |
| `cache ls` | Which cache lineages this worker holds, their generations, size and last restore |
| `cache prune` | Evict: expired lineages and images, then least recently used under the free-space watermarks |

A run is named by its node reference — `mill#18` — or by the run id `status`
prints. Anything carrying a `#` is a node reference; anything else is a run
id. A node reference resolves to that node's most recent run in the ledger,
so the reference an operator already has in front of them is enough; a
reference the ledger holds no run for is told so — *the ledger holds no run
for node mill#99: the mill has never worked it* — rather than answered with
silence.

## Views

The readers size their answer with `--view`, as skift's tools do, so an
agent that starts narrow does not fill its context with a backlog.

| View | What it is |
|---|---|
| `refs` | Identifiers alone: what to ask about next |
| `summary` | The fields worth reading at a glance. The default |
| `full` | Everything the ledger holds, in the wire's own spelling |

## status

Runs by state, with the step each is on, how long it has been going, what it
has cost, and the gate a waiting one is blocked on. With no `--status`
filter this is every run that has not ended.

A run listed here whose node skift has since closed — dropped, or completed
by a person — does not stay: the worker's sweep ends it within a sweep
interval (`--sweep-interval`, fifteen minutes by default) of noticing. It is
`done` when the run's own pull request merged, and otherwise `failed`, with
the reason on the event `history` shows. It does stay while the forge cannot
say which (`docs/ledger.md` §Sweep), and on a host with no worker it stays
until someone runs `mill sweep` (§sweep).

A worker that `claim_command` (§Configuration) is holding shows as
`worker state: waiting-on-claim-command`, with the command's reason under it.

The header line names what the worker claims from: if a worker shares this
process (`serve --work`), its own `--project` and `--label` filters; otherwise
`project` in the configuration file (§Configuration), read for this line
alone — empty is every project the reader's principal may read, and a list
is only those. `status`'s own `--project` is a different thing: it narrows
which rows this listing shows, not what a worker claims.

```
$ mill status
worker claims from: every project
NODE       STATUS   STEP       ATTEMPT  ELAPSED  TOKENS       USD    GATE
millcli#1  running  implement  1        0s       184213/9820  $1.06  -
1 held, 0 parked or unowned
```

`TOKENS` is input/output, summed over models. `USD` is the rate table `cost`
prices with (§cost, `docs/ledger.md` §usage) applied to the same totals —
`-` for a model the table names no rate for.

The line below the table counts runs a worker can confirm it is actually
driving right now (a lease held on a `selecting` or `running` row whose
latest attempt did not abort) apart from every other listed run — parked,
waiting, or one whose last attempt was cancelled. It cannot rule out the one
case ledger columns alone never can: a lease a dead worker never released
and skift has not yet expired: for a guaranteed answer before a deploy, use
`mill drain --wait`, not this count.

`MACHINE` is the machine a run on the `machine` backend runs in, as the
ledger's workspace row names it (`ledger.md` §workspaces); `-` for a local
run. `--view full` adds `IMAGE`, the derived digest it booted, `VETH`, and
`CACHES`, each lineage as `<scope>/<name>@<restored>` with `->` and the
generation it promoted once the run has finished.

A workflow row the store cannot decode — one a mill of another version
wrote, with a field this one's schema does not have — does not stop the
listing. The run on it is still listed, with no `STEP`, because the step is
derived from the definition; and after the table one line on standard error
names the row and the field:

```
warning: workflow 01K4… does not decode and was left out: field "model": proto: (line 1:2): unknown field "model"
```

The row is reported and nothing else: not deleted, not repaired. `workflow
list` says the same of a row it leaves out, and a worker starting on the
`machine` backend, whose reconciliation reads the same listing, logs the same
line and starts. The remedy is the operator's; for the development database
it is `make db-reset` ([runbook.md](runbook.md)).

`--ended` lists runs that have ended instead of ones still live, newest-ended
first, one page at a time; `--since` narrows it to a window (`24h`, `7d`).
Every row gains `LAST STEP` — the step the run most recently attempted, and
the status that attempt ended in, `-` for a run that never attempted one —
and `ROUNDS`, one plus the number of revise rounds it took, matching what
`inspect` reports for the same run. `--limit` sets the page size, up to 200
(50 by default; a limit above 200 is silently clamped); when a page is not
the last, a line below the table names the cursor that continues it:

```
$ mill status --ended --since 24h --limit 1
worker claims from: every project
NODE       STATUS  STEP       ATTEMPT  ELAPSED  TOKENS  USD  GATE  MACHINE  LAST STEP           ROUNDS
millcli#1  failed  implement  1        3m       -       -    -     -        implement (failed)  1
next: --cursor MjAyNi0wOS0yMVQxNToxNToxMS4xMjc3NzRafDAxTTMyOEozNEExVzNaUUNHTjQ2TkpIUEo3
```

Passing that line's `--cursor` back in continues to the next page; a page
with nothing left to page prints no `next:` line.

`--follow` (`-f`) prints the listing once, then keeps the ledger's change
stream open (`WatchRuns`, `docs/ledger.md` §events) and prints a line per
event as runs make them — a step starting, closing or failing — oldest
first, across every run `--project` narrows to. Unlike `logs --follow` this
has no end state to exit on: every run, not one, so it keeps going until
ctrl-C, which exits 0. A broken stream, including `mill serve` restarting,
reconnects from the last cursor seen, so a follow resumes with no gap and no
duplicate.

```
$ mill status --follow
worker claims from: every project
NODE       STATUS   STEP       ATTEMPT  ELAPSED  TOKENS       GATE
millcli#1  running  implement  1        0s       184213/9820  -
2026-09-21T16:04:08Z  step_started  millcli#1  01M20W…/implement
2026-09-21T16:05:52Z  step_closed   millcli#1  01M20W…/implement
```

Each line is when, what happened, the node, and the run (and step, once the
event belongs to one) — the fields the stream carries, no before/after: use
`inspect` for what an attempt actually did.

## inspect

One run in full: the workflow version it follows and every attempt in order,
with the evidence that closed it, how its process ended, and what it cost.

```
$ mill inspect millcli#1
millcli#1 run 01M20W6CBS8NX5QRG9XPYTD21P generation 1
  status    running
  workflow  quick-fix@fb2764fd70fd
  step      implement attempt 1
  branch    mill/millcli-1
  tokens    184213/9820

STEP            ATTEMPT  STATUS   EXIT  EVIDENCE     VALUE
select          1        closed         structured   workflow=quick-fix
gather-context  1        closed         artifact     sha256:3f3f3f3f3f3f3f…
implement       1        running        unspecified  -
```

A run on the `machine` backend shows its machine under the header, from
the ledger's workspace row (`ledger.md` §workspaces): the name and unit, the
derived image digest it booted, the host side of its network link, and one
`cache` line per lineage with the generation the run's copy was restored
from and the one it promoted — `-` until the run has finished, and for a copy
the run discarded. A local run shows none of these.

```
  branch    mill/millcli-1
  machine   mill-01m20w6cbs8nx5qrg9xpytd21p (mill-machine@01m20w6cbs8nx5qrg9xpytd21p.service)
  image     sha256:3c9a43f2…
  veth      ve-mill-01m20w
  cache     global/mise restored 3 promoted 4
  cache     repo/9f1c…/go-build restored 0 promoted -
```

`VALUE` is the claim the mill verified — a SHA, a URL, an artifact digest, a
gate node's id — and not a description of it. `select` is the ledger's record
of which workflow was chosen and why; no workflow declares it.

`--view full` adds each attempt's kind, session and `TOKENS`: the adapter's report
as `status` shows it, and, for an attempt whose session ran behind the
credential gateway, the gateway's own count beside it as `gateway:in/out`
(§cost, `docs/sandbox.md` §Credentials). It adds `USD` beside `TOKENS` too,
priced the same way as `status` and `cost`.

A step that closed on a verdict shows the decision, and any blocking finding
inline as `criterion: summary` — a blocking finding is what the reviewer held
against the work, and reading it should not cost a second command. Notes are
not shown: they decided nothing.

```
review-plan     1        closed         verdict      approve
review          1        failed
review          2        closed         verdict      approve (AC-2: the assertion is thin)
```

A `revise` closes nothing, so the attempt it failed has no evidence and no
value: that is the empty row above. The verdict behind it is on the node in
skift, as a text artifact named `<step>-<generation>.<attempt>.md` carrying the decision,
every finding, and the id of the session that reviewed
([domain-model.md](domain-model.md) §Verdict). The same findings are the next
attempt's prompt, and `mill logs --step review` is the session that wrote
them.

## explain

Where a run is, why that step is open, what would close it, how many attempts
it has used, and what it is waiting on. This is the tool to reach for when
asked why a run is stuck.

```
$ mill explain millcli#1
millcli#1 run 01M20W6CBS8NX5QRG9XPYTD21P is running
  step      implement (skill) running
  evidence  artifact would close it
  attempts  1 of 3 retries
  waiting   step implement to produce artifact evidence
```

A run that is `waiting` or `parked` is blocked on a skift gate, and only a
person can answer it. `explain` names the gate node and its ask, which is
what somebody needs in order to go and answer it:

```
$ mill explain millcli#1
millcli#1 run 01M20W6CBS8NX5QRG9XPYTD21P is waiting
  step      merge (gate) running
  evidence  status would close it
  attempts  1 of 1 retries
  gate      millcli#2
  ask       Merge !412 for millcli#1?
  waiting   a human to answer gate millcli#2
```

A run sent back with `mill rerun` is `stopped`, and the gate it was waiting on
still blocks its node until a person completes it. `explain` asks skift and
names that gate too:

```
$ mill explain millcli#1
millcli#1 run 01M20W6CBS8NX5QRG9XPYTD21P is stopped
  step      implement (skill) superseded
  evidence  artifact would close it
  attempts  0 of 3 retries
  gate      millcli#2
  ask       Merge !412 for millcli#1?
  waiting   a human to complete gate millcli#2, then a worker to resume at step implement
```

`attempts` counts what the circuit breaker counts: every attempt since a person
last paid for more, by answering a park gate or with a `rerun`. `status` reads
only the ledger, so it shows such a run as `stopped` and names no gate.

Resolving the gate's reference and title needs skift: `--skift-socket` (or
`--skift-address`), or `$SKIFT_SOCKET` (or `$SKIFT_ADDRESS`). Without them, or
when skift does not answer within five seconds, the gate's id is printed and
nothing else is lost. A `stopped` run has no id to print, so its `waiting` line
says skift could not be asked. Settings that name two skifts are different:
`explain` refuses to run until one is dropped (§Configuration).

## logs

A run's activity, oldest first, read over the `Logs` RPC
([activity.md](activity.md) §The RPC) rather than a file on this host: the
store holds the record now, so `mill logs` reads a run's log wherever it was
made, from a host with no log directory of its own. With no `--step` this is
the whole run, every attempt of every step in order; `--step` narrows to one
step, `--attempt` to one attempt of it. `attempt_started` and `attempt_ended`
are records in the stream, so `mill logs` prints them as the boundary each
fold opens and closes on, rather than a viewer inferring one from silence.

```
$ mill logs mill#18
-- gather-context attempt 1 started --
2026-09-08T16:03:40Z tool Read call=toolu_004
-- gather-context attempt 1 ended: closed --
-- implement attempt 1 started --
2026-09-08T16:04:08Z text reading the work order
2026-09-08T16:04:11Z tool Read call=toolu_017
2026-09-08T16:04:11Z result call=toolu_017 ok out=package cli assembles the cobra command tree…
2026-09-08T16:05:52Z usage claude-sonnet-4-5 in=184213 out=9820
-- implement attempt 1 ended: closed --
```

Without `--follow` the whole answer is printed once, through `$PAGER` when
stdout is a terminal (`--no-pager` to skip it, `--pager-end` (`-e`) to open
at the end, `LESS=FRX` when the operator has not set their own), and the
command exits 0.
`--follow` (`-f`) prints the last `--tail` records (10 by default;
`--no-tail` for the whole run first) and then keeps the stream open,
printing new records — including a later step's own boundary — as the run
makes them, straight to stdout with no pager, until the run ends: exit 0
`done`, 1 `failed`/`abandoned`, 3 `waiting` on a gate, 4 `parked`, or 2 if
the stream itself broke. A followed stream over a run that is waiting or
parked names the gate it stopped on:

```
$ mill logs mill#19 --follow
…
-- waiting on gate mill#19/approve --
$ echo $?
3
```

`--json` emits one `Activity` JSON line per record instead, for a script.

The redaction happened at write time and there is no unredacted copy: a value
a session registered with the workspace's `redact` verb was masked before it
reached the record. Full tool output is never written; a summary line per
result is.

Every kind of step writes one. A **check** step has no session and no events,
so its record is what its command wrote: the exit status, then stdout when
the check's contract keeps it, then stderr — which is where a check says why
it failed.

```
$ mill logs mill#18 --step clean-tree
-- clean-tree attempt 1 started --
2026-09-08T16:11:02Z check clean-tree exit status=1
2026-09-08T16:11:02Z check clean-tree stderr begin bytes=29
the tree is dirty: README.md
2026-09-08T16:11:02Z check clean-tree stderr end
2026-09-08T16:11:02Z check clean-tree failed: exited 1
-- clean-tree attempt 1 ended: failed --
```

A **skill** step whose harness refused or crashed carries the harness's own
standard error under a `harness stderr` banner — for the claude adapter, the
sidecar's, bounded to the last 64 KiB. A sidecar that dies before writing its
terminal record leaves its stack trace there and nowhere else, and the
failure's own message is that stream's last twenty lines rather than the one
line a crash ends on.

The MCP `logs` tool calls the same RPC with `tail`, defaulting `step` to the
step the run is on.

## history

The run's audit trail, oldest first: what changed, when, and under which
worker. The record of a run that has already ended, when `inspect` has been
superseded by later attempts. A run the sweep ended carries a `failed`
event whose `reason` says why — `node dropped underneath the run`, or
`node completed outside the run` — or a `done` one when the node's
completion was the run's own and the store had missed it, or when the run's
pull request was merged by hand.

```
$ mill history millcli#1
WHEN                  OP              AFTER
2026-09-08T16:04:08Z  create_run      generation=1 lease_id=01HZZZ… status=selecting
2026-09-08T16:04:08Z  start_step_run  attempt=1 kind=skill step_name=select
2026-09-08T16:04:08Z  close_step_run  auto_approved=false evidence_kind=structured status=closed
2026-09-08T16:04:08Z  start_step_run  attempt=1 kind=skill step_name=gather-context
2026-09-08T16:04:08Z  close_step_run  auto_approved=false evidence_kind=artifact status=closed
2026-09-08T16:04:08Z  start_step_run  attempt=1 kind=skill step_name=implement
```

`--view full` adds the step run, the worker, and the fields as they were.

## cost

One window of usage rolled up four ways, because "what did this cost" is
asked of a run, of a workflow, of a step and of a model. `--since` takes a
window such as `24h` or `7d`; `--until` takes the same kind of window, this
long ago, for a bound below now instead of below `--since`. `--bucket day`
adds a fifth table, one row per UTC calendar day, for a window wider than a
glance.

```
$ mill cost --since 7d --bucket day
RUN        SOURCE   INPUT   OUTPUT  CACHE READ  CACHE WRITE  USD
millcli#1  sdk      184213  9820    1204331     0            $1.06
millcli#1  gateway  184301  9820    1204331     0            $1.06

WORKFLOW                SOURCE   INPUT   OUTPUT  CACHE READ  CACHE WRITE  USD
quick-fix@fb2764fd70fd  sdk      184213  9820    1204331     0            $1.06
quick-fix@fb2764fd70fd  gateway  184301  9820    1204331     0            $1.06

STEP                             SOURCE   INPUT   OUTPUT  CACHE READ  CACHE WRITE  USD    REACHED  PASSED  DIED  RETRIED  REVISES  ATTEMPTS
quick-fix@fb2764fd70fd/implement sdk      184213  9820    1204331     0            $1.06  12       11      1     3        2        15
quick-fix@fb2764fd70fd/implement gateway  184301  9820    1204331     0            $1.06  12       11      1     3        2        15
quick-fix@fb2764fd70fd/lint      -        0       0       0           0            -      12       12      0     0        0        12

MODEL                       SOURCE   INPUT   OUTPUT  CACHE READ  CACHE WRITE  USD
claude-sonnet-4-5           sdk      184213  9820    1204331     0            $1.06
claude-sonnet-4-5-20250929  gateway  184301  9820    1204331     0            $1.06

DAY         SOURCE   INPUT   OUTPUT  CACHE READ  CACHE WRITE  USD
2026-09-20  sdk      90112   4210    602165      0            $0.51
2026-09-21  sdk      94101   5610    602166      0            $0.55
```

SOURCE is who counted: `sdk` is the adapter's report of what the harness
billed, and `gateway` is the credential gateway's own count of the upstream's
`usage` block on every response it forwarded, taken from outside the session
(`docs/sandbox.md` §Credentials). A run with no gateway in front of it has
`sdk` rows alone. The two are listed beside each other and never summed into
one: the adapter's rows are what `status` and `inspect` call the cost and
what is posted to skift, and the gateway's are the check on them — the
gateway sees the CLI's side requests the SDK does not report, and names the
model by its resolved id.

USD is the rate table applied at query time (`docs/ledger.md` §usage):
dollars per million tokens by model, from the worker's `rates` config or the
packaged default at `/usr/share/mill/rates.yaml` when it names none. It
reads `-` for a source with no usage row in the window, and for a model the
table names no rate for — never `$0.00`, since the two mean different
things.

The MODEL table is summed from the rows the STEP table renders — every step's
bucket carries its own totals per model and per source — so the two tables
agree by construction and one of them cannot come back empty under the other.

STEP is keyed by `<workflow>@<version>/<step>`, not by step name alone: two
versions of one workflow are two groups, because a step's shape — and so
what it costs and how often it dies — can change between them. Its rows also
carry the funnel a step run goes through, counted from `step_runs` in the
window rather than from `usage`, so a check or gate step that never bills a
model still gets a row — SOURCE reads `-` and the four token columns read
`0`, but REACHED through ATTEMPTS are real. REACHED is runs that attempted
the step at least once; PASSED is runs with a closed attempt; DIED is runs
whose *last-started* step run — not their last failed one — was this step,
on a run that ended failed or abandoned; RETRIED is runs that needed more
than one attempt; REVISES is attempts elsewhere in the window whose
feedback answers this step's verdict; ATTEMPTS is every attempt, retried or
not.

## workflow show

One stored version as a run would walk it: what closes each step, the skill
body it pins, what its workspace handle grants, how many times it may fail
before the breaker parks the run, and what a failure does. This is the
definition; `inspect` shows what a run made of it.

`mill workflow show <name>` is the newest version of that name; `<name>@<version>`
and `--version <version>` both name a particular one.

```
$ mill workflow show quick-fix
quick-fix org 1a91a9657d7eca08735284abc1ba22c4aa4a500dd65527b3aab9ad0cf78c8eff

STEP            KIND   EVIDENCE  SKILL                        CAPABILITIES     RETRIES  ON FAILURE        SESSION
gather-context  skill  artifact  gather-context@7f2f5a2074f3  read             2        park              implement
implement       skill  artifact  implement@6d0a3794a0cd       read,write,exec  3        park              implement
commit          skill  commit    commit@6c1aea33c155          write            2        park              implement
clean-tree      check  exit      -                            exec             3        revise:implement  -
pr              skill  url       pr@63bfc09f1e95              forge            2        park              implement
merge           gate   status    -                            -                1        park              -
```

The `SKILL` column is the name and digest of the body the harness will be
handed. A workflow version is the hash of the definition and a step pins its
skill by name and digest, so the version on the header line is the version
`workflow list` prints for the same push, and one changed byte of one skill
body is a new digest here and a new version there. A check step and a gate
step pin no skill and print `-`.

The same for the tier that plans first. A step's harness options follow the
steps, printed as the JSON they are stored as: mill interprets no key of one
and has nothing else to say about it, and what an operator wants here is what
the step will hand the harness.

```
$ mill workflow show feature
feature org 6415ee6fe8105d1764a4031dd70037b947145c505e81a01559b3f07ae4ba1ce2

STEP            KIND   EVIDENCE  SKILL                        CAPABILITIES     RETRIES  ON FAILURE        SESSION
gather-context  skill  artifact  gather-context@7f2f5a2074f3  read             2        park              implement
think           skill  artifact  think@2337c82ccc2c           read             2        park              implement
plan            skill  artifact  plan@f076e8dd3ef0            read,write       2        park              implement
review-plan     skill  verdict   review-plan@8c1b12c1d413     read             2        revise:plan       review
plan-approval   gate   gate      -                            -                1        park              -
implement       skill  artifact  implement@6d0a3794a0cd       read,write,exec  2        park              implement
simplify        skill  artifact  simplify@b8333c666bef        read,write,exec  2        park              implement
commit          skill  commit    commit@6c1aea33c155          write            2        park              implement
clean-tree      check  exit      -                            exec             3        revise:implement  -
pr              skill  url       pr@63bfc09f1e95              forge            2        park              implement
review          skill  verdict   review@68e660b64496          read             2        revise:implement  review
merge           gate   status    -                            -                1        park              -

STEP            HARNESS  OPTIONS
gather-context  claude   {"effort":"medium","model":"sonnet","tools":{"allow":["Glob","Grep","Read"]}}
think           claude   {"effort":"high","model":"opus","tools":{"allow":["Glob","Grep","Read"]}}
plan            claude   {"effort":"high","model":"opus","tools":{"allow":["Glob","Grep","Read","Write"]}}
review-plan     claude   {"effort":"high","model":"opus","tools":{"deny":["Write","Edit","Bash","NotebookEdit"]}}
implement       claude   {"effort":"high","model":"opus","tools":{"allow":["Bash","Edit","Glob","Grep","Read","Write"]}}
simplify        claude   {"effort":"medium","model":"opus","tools":{"allow":["Bash","Edit","Glob","Grep","Read","Write"]}}
commit          claude   {"effort":"medium","model":"sonnet"}
pr              claude   {"effort":"medium","model":"sonnet"}
review          claude   {"effort":"high","model":"opus","tools":{"deny":["Write","Edit","Bash","NotebookEdit"]}}
```

The two workflows share four skills: `feature`'s `gather-context`,
`implement`, `commit` and `pr` steps name `quick-fix/<skill>`, and the record
they pin is the one `quick-fix` pins — same name, same digest. Pushing the
second of them says so, one line per skill: `skill implement 6d0a3794a0cd
unchanged`.

## workflow list

The versions the store holds, newest of each name unless `--all-versions`;
`--name`, `--project` and `--scope` narrow it. A row the store cannot decode
is left out and named on standard error, as `status` names it.

A run selects from what is stored here, never from a directory on disk: the
newest version this command prints for a name is the one a run without an
explicit `--workflow` version pin follows. Newest means newest by when it
was last pushed, not first created: a version pushed again moves back to
the top even though its row is not new. `mill serve` pushes every directory
under `workflows-root` (§Configuration) at its own start, so what this
prints follows a merged change to a workflow directory once the service
holding it has restarted, with no `mill workflow push` in between.

```
$ mill workflow list
NAME       SCOPE  VERSION       STEPS  CREATED
quick-fix  org    1a91a9657d7e  7      2026-09-11 06:12
feature    org    6415ee6fe810  13     2026-09-11 06:12
```

## workflow push

Store a workflow directory — `workflow.yaml` beside `skills/` — as a
version, and every skill its steps pin. The version is the hash of the
definition, so pushing unchanged files stores nothing and names the version
already there; one changed byte of one skill body is a new digest and a new
version. Pushing a version that already exists still moves it back to the
one `workflow list` and a new run select: the last push wins, not the first
creation. `--scope org|project` overrides the definition's scope,
`--project` names the project when the scope is `project`. A definition the
loader refuses — a step with no `timeout`, a preparatory step with a
check's contract — is refused here, naming the step. Needs the `operator`
role.

## workflow pull

Write a stored version back out as `workflow.yaml` and one `SKILL.md` per
skill step, in a directory `push` accepts unchanged; `--version`,
`--scope` and `--project` name which. A skill that carries scripts, assets
or references cannot be written back: the store keeps their digests, not
their bytes.

## doctor

Fourteen probes, one line of reason each — `mcp` and `workflows` report one
line per configured server or checked workflow, so a host with several of
either has more than thirteen lines. Every
probe is reported; the command exits non-zero when any of them failed. A
probe that passed with something still worth looking at is marked `warn`
and does not fail the command.

Before the probes, one line names what the worker claims from: if a worker
shares this process (`serve --work`), its own `--project` and `--label`
filters; otherwise `project` in the configuration file (§Configuration) —
empty is every project its principal may read, and a list is only those.

```
$ mill doctor
claims from: every project
pass  socket     /run/user/1000/mill/mill.sock answers; mill 0.0.0-dev
pass  schema     migration 18, current
pass  skift     /run/skift/skift.sock answers; this account is a principal on mill, 1 node(s) ready for an agent
fail  sidecar    sidecar/dist/main.js did not answer: claude: the sidecar answered nothing before it exited
fail  signing    no signing key under ~/.local/state/mill/workspaces/signing
pass  forge      https://github.com/octo-org/thing.git accepts the credential store's forge-token ($CREDENTIALS_DIRECTORY/forge-token) as octocat
pass  notify     contrib/notify/thicket-send.sh accepts a probe notice
pass  workspace  local: a clone under the mill's account
pass  isolation  SKIFT_SOCKET and MILL_SOCKET are dead paths, neither /run/skift/skift.sock nor /run/user/1000/mill/mill.sock
pass  space      local: no sandbox volume to watch
pass  activity   /var/lib/mill/logs: 214 frame(s), 37 twin(s), 106M, oldest 42 day(s) old; policy twin_days=7
warn  gateway    https://api.anthropic.com answers a token count through the gateway with credential:774fdbe2; the credential was minted 2025-09-30, more than 11 months ago; a setup-token lasts a year — mint a new one
pass  mcp        playwright: 23 tools
pass  workflows  feature: store matches disk at 6415ee6fe810
```

| Probe | What it checks |
|---|---|
| `socket` | `mill serve` answers on its unix socket, and which version |
| `schema` | The database is migrated to the schema this binary carries |
| `skift` | Skift answers, and this account resolves to a principal that may read the project. The line names what was dialled, the socket or the address. A skift that does not answer fails with the cause and what to do: over a socket, check that skift runs and that the path is right; over an address, check the address, that `tailscale status` shows the host and that the tailnet's access rules let this machine through. One that answers with an error gets no connection advice: `unauthenticated` says to have this account, or over an address this machine's tailnet node, bound to a principal; `not_found` and `permission_denied` say to check `--project`; anything else points at skift's log |
| `sidecar` | The harness sidecar starts, parses one frame, and answers |
| `signing` | The commit signing key exists and some project's `allowed_signers` names it — a checkout's, or the project's repository directly when no checkout exists yet |
| `forge` | The forge accepts the credential the mill holds — the credential store's `forge-token`, else `$MILL_FORGE_TOKEN` (§Forges) — through the adapter a run would deliver with. The line names where the credential came from. On GitHub it names the account the token authenticates as, and a token that has expired, or lacks one of the permissions §Forges lists, fails naming the credential and what it lacks. A `forge` setting that names no adapter fails here too |
| `notify` | The configured notify command runs and accepts a probe notice |
| `claim` | The configured claim command runs and gives an answer mill can use (§Configuration). The line says claim or not now, with the reason. A host with none configured passes and says so |
| `workspace` | Which workspace backend a run works in, and for `machine` whether the sandbox root is btrfs |
| `isolation` | A session's own tools never see the production skift or mill socket: a throwaway workspace is attached and its environment checked for `SKIFT_SOCKET`/`MILL_SOCKET` naming a dead path, not the socket this host actually serves (docs/sandbox.md §Credentials). When skift is reached by address the probe still checks those two paths, and is marked `warn`: it does not check whether a session can reach the address |
| `space` | For `machine`, free space on the sandbox volume against the eviction watermarks (`cache-high-watermark`, `cache-low-watermark`): pass above the low one, warn between, fail below the high one — eviction runs at every promotion and the host is short of space |
| `activity` | The frames and twins held under `--log-dir`: the count of each, their bytes, the oldest one's age, and the retention policy in force for `--project` (`retention`, `retention-projects`; docs/activity.md §Lifecycle "Retention"). A host with no `--log-dir` configured reports one line saying so |
| `gateway` | The credential gateway's upstream answers one token count through it with the configured credential, and the credential's age against `model_credential_minted` |
| `mcp` | Each `mcp-servers` entry (§Configuration) is started, sent `initialize` and `tools/list`, and stopped: one line per server, naming its tool count or what kept it from answering — a missing binary, a non-zero exit, or no response before the probe's own timeout. A host with none configured reports one line saying so |
| `workflows` | Each workflow directory under `--workflows-root` (§Configuration) against the newest version the store holds for its name: one line per workflow, naming the two versions when they disagree. A host with no `workflows-root` configured reports one line saying so |

`sidecar`, `signing` and `forge` ask the worker behind `--socket` to run
themselves, over the same `WorkerService` a run's own store connects
through, and report the worker's own verdict verbatim: this is what makes
`mill doctor` on a client host — a Mac reaching a Linux worker through a
forwarded socket, say — report the worker's sidecar, signing key and forge
credential, not a search of files that were never going to be on the
client's disk (docs/architecture.md §"One binary, two faces"). A `mill
serve` with no `--work` in it, or an older one, mounts no route for that
service; against one of those, the three probes fall back to the file search
below, run on the host `doctor` itself is on. `doctor` run on the worker's
own host asks the same RPC first and gets the same answer a remote client
would, which is the more authoritative one: it reads `--work`'s actual
configuration rather than `doctor`'s own flags, which may not agree with it.
Either way the reported line does not say which path answered it: the two
are meant to agree, since the RPC runs the same checks below in the worker's
own process.

The probes take the worker's own flags for what they check — `--skift-socket` or `--skift-address`
and `--project` for skift, `--sidecar` and `--env-mode` for the sidecar,
`--workspace-dir`, `--identity` and `--name` for the signing key, `--project`
and `--forge` for the forge — the repository is the skift project's
`vcs_url`, the adapter is the file's `forge` or the host's —
`--notify-command`, `--claim-command`, `--workspace` and `--sandbox-root`, and
the gateway's — so a host is probed as its worker is configured, or as a flag
says to try it. The deployment's configuration file (§Configuration) fills
the flags the command line left alone for the settings a deployment keeps
there and nowhere else: `sidecar`, `env_mode` and `workspace-dir`, so a
packaged host's installed sidecar and state directory are what is probed;
`workspace` and `sandbox-root`; `notify_command` and `claim_command`; and the
gateway's. The
sockets resolve as they do for every face — `--socket` and
`--skift-socket` (or `--skift-address`), then `$MILL_SOCKET` and `$SKIFT_SOCKET`
(or `$SKIFT_ADDRESS`), then the file's `socket` and `skift-socket` (or
`skift-address`), then the default — so a host whose file names
the paths is probed with no flag and no variable. `--project` resolves the
same way — the flag, then `$SKIFT_PROJECT`, then the file's `project` (its
first entry, when the file names more than one) — so a host whose file
names the project, and nothing else, still has `skift`, `signing` and
`forge` probed against it.

The sidecar probe sends a `cancel` request on stdin. Cancellation reaches a
running sidecar as SIGTERM, so a cancel on stdin is a frame the sidecar
understands and refuses by contract: it never starts a session, never reaches
the Claude API, and bills nothing. Its refusal is the answer the probe wants.

The signing probe looks for the key in an `allowed_signers` file of a
project checked out under `--workspace-dir`. A fresh host has a key —
homestead makes it at provisioning — and no checkout yet, nothing for that
scan to find; when the forge `--project` names implements the contents API
(GitHub today, not GitLab), the probe asks the project's repository
directly for the same file before failing, so such a host is green before
its first run. Neither a checkout nor a repository naming the key is a
plain failure, same as today.

The notify probe runs the deployment's `--notify-command` — the file's
`notify_command`, when no flag names one — with `{"kind":"probe"}` on its
standard input and nothing else: no gate, no node, no run. A notifier that
routes on `kind` can tell a health check from a person's decision and stay
quiet, and the shipped example does. A host with no notify command configured
passes and says so: filing a gate that reaches nobody is a supported choice,
because the answer is written in skift either way (docs/architecture.md
§"Gate steps").

The workspace probe reports the kind in effect — `--workspace`, else the
file's `workspace`, else `local` — the same way a run chooses it
(docs/architecture.md §"The workspace"). Under `local` there is nothing to
probe beyond naming it. Under `machine` it asks what filesystem the sandbox
root is on — `--sandbox-root`, else the file's `sandbox-root`, else
`/var/lib/mill`, or `/home/agent/mill` when `systemd-detect-virt --container`
says the worker is itself inside a machine (docs/sandbox.md §Self-hosting;
`run`, `work` and `cache ls` default the same way) — and fails naming the
filesystem it found when that is not btrfs, because ephemeral roots, cache
lineages and eviction are all subvolume operations (docs/sandbox.md
§Storage):

```
fail  workspace  machine: sandbox root /var/lib/mill is xfs, not btrfs (docs/sandbox.md §Storage)
```

That is the whole of the probe. What else a machine needs of the host is not
probed: the template unit and its polkit rule, the helper and its sudoers
rule, `/run/mill`, the proxy, Harbor and the base image subvolume. Each is
found by the first run that needs it — `Check` refuses a missing `/run/mill`
before a claim, an unstartable unit or an unreachable Harbor fails the run's
provision naming what it asked for, and a proxy that does not answer is the
toolchain step's finding (`docs/sandbox.md` §"Failure modes") — and by
homestead's own specs for the roles that provide them.

The gateway probe is the credential gateway of `docs/sandbox.md`
§Credentials, asked the way a session would ask it. When `gateway: true` is
configured — `--gateway`, else the file — the doctor loads the upstream
credential from `--model-credential-file` (the file's `model-credential-file`,
else `$CREDENTIALS_DIRECTORY/claude-oauth`; never the environment), builds
the gateway in process, mints a step token for the probe alone, and sends one
`POST /v1/messages/count_tokens` through it to `--gateway-upstream`. The
probe does not listen: `--gateway-listen`, the address a worker's gateway
binds, is accepted for the file's sake and not used. A token
count is answered without billing, so the probe costs nothing and proves the
whole path: the file is there, the gateway accepts a step token, the upstream
accepts the swapped credential. It fails naming the file when the credential
is absent, and naming the upstream's status when it refuses:

```
fail  gateway    gateway: no upstream credential: /run/credentials/mill.service/claude-oauth: open …: no such file or directory
fail  gateway    gateway: api.anthropic.com answered 401 to the probe: {"type":"error","error":{"type":"authentication_error",…
```

The request carries every header mill itself sets on a real session's
request too — `Authorization`, `Content-Type` and `anthropic-version` — and
no more. Headers a real session also carries, like `anthropic-beta` and
`user-agent`, are chosen by the Claude Agent SDK inside the sidecar process
at request time, not by anything mill holds, so the probe cannot mirror them
without hardcoding a guess that would drift, unnoticed, the moment the SDK
changes what it sends. A credential the upstream would only accept alongside
one of those headers can fail this probe and still pass a real run.

The credential is a `claude setup-token`, which lasts a year, and the CLI's
own three-day expiry warning applies only to `/login` credentials, so the
doctor is where the age is watched: `model_credential_minted: YYYY-MM-DD` in
the configuration file records when it was minted, and the probe warns from
eleven months on — and warns that it cannot check when the date is not
written down. The probe never prints the credential; the line names it by a
fingerprint of its hash, as the gateway's log does. A host with no gateway
configured passes and says so: its sessions run on the account's login.

**What the skift probe cannot check.** Skift's API exposes no whoami and its
principals carry no name ([skift's domain model](https://github.com/steading-ai/skift)
§Principal: a principal is an id, an org and a kind). A successful `Ready`
proves the socket is there and that this account resolves to a principal that
may read the project; that the principal is the one called `mill` is not a
question skift will answer today. Closing that gap is skift's to do.

## run

Drive one ready node in the calling process, on the code path a worker uses.
`mill run --help` has the flags. What a script or a timer needs is what it
means when the command ends.

| Exit | Meaning |
|---|---|
| 0 | The run needs nothing more from this process. That is not the same as finished: see below |
| 1 | It could not go on: a step or a service failed, the node was not ready, or a stop had to kill the step |
| 75 | This process lost the run's lease and could not take it back, usually because another worker has it. It wrote nothing more |

**Zero covers several endings.** The node is done; a gate is filed and waits
for a person; a step used its retries and the run is parked on a gate; a
person denied a gate; `mill cancel` stopped the step; a signal stopped the run
at a step boundary; or the node was already closed in skift, and all that was
left was to end its run `done` or `failed` to match. The node alone
does not tell them apart, since waiting and parked both leave it blocked. Ask
the ledger:

```
$ mill logs mill#18 --follow --tail 1
```

It exits 0 for `done`, 1 for `failed` or `abandoned`, 3 for `waiting` and 4
for `parked` (§logs). A run that was stopped has not ended, so a follow of it
keeps waiting; give it a timeout, or read `mill status`.

**A stop takes up to three signals.** SIGTERM, SIGINT and SIGHUP all
count, except a SIGHUP that `nohup` has the process ignore.

1. The first lets the step in flight finish, gives the lease back and exits 0.
   A question at a gate is withdrawn and the gate stays open.
2. The second, or `--grace` running out (30s by default), kills the step, gives
   the lease back and exits 1. A kill that lands after the node was completed
   changes nothing, and exits 0.
3. The third exits at once. So does a minute of clean-up.

The next claim resumes the run at the step it stopped on. When the lease could
not be given back, because of a third signal, a SIGKILL, or a skift that was
not answering, the node cannot be claimed until the lease's TTL runs out.
SIGKILL can also leave the step's processes running. Under systemd, allow
`--grace` plus that minute in `TimeoutStopSec`.

## cancel

Ask the worker holding a run to stop the step it is on. This sets
`cancel_requested` and writes nothing else; the worker acts on it
([architecture.md](architecture.md) §Cancel).

```
$ mill cancel mill#18 --reason "the wrong branch"
cancel requested on mill#18 run 01M20W6CBS8NX5QRG9XPYTD21P at step implement; the worker stops at its next heartbeat
```

Within one heartbeat interval plus the step's grace period: the session is
stopped through the adapter, the attempt is recorded `aborted` with reason
`cancelled`, and the lease is released `preempted` with detail `cancel`.

A cancelled run is not a failed one. It keeps its workflow, its branch and
its status, so `mill run` on the same node resumes at that step with the next
attempt. `mill restart` is the verb that throws the work away instead.

## drain

Ask the worker behind `--socket` to stop claiming and let every run it
already holds reach its next step boundary before releasing the lease —
preempted with detail `drain`, no attempt aborted — rather than aborting
whatever is in flight ([architecture.md](architecture.md) §"Failure and
stop").

```
$ mill drain
drain requested; the worker stops claiming and releases each run in flight at its next step boundary
```

The call is fire-and-forget: it returns once the worker has been asked, not
once it is actually idle. `--wait` blocks until `mill status`'s underlying
Probe reports the worker idle, or `--timeout` (default 5m) elapses first,
in which case it exits non-zero naming the timeout:

```
$ mill drain --wait --timeout 30s
drain requested; the worker stops claiming and releases each run in flight at its next step boundary
worker is idle; drain complete
```

## rerun

"The work up to here is fine, redo from this step." Every step from the one
named through the step the run is on is superseded — the same mechanism a
`revise` verdict uses — and the run is left resumable at the named step.

```
$ mill rerun mill#18 --from implement
rerun mill#18 run 01M23T3ZQA2ZE8MD2V9ZAEKPZA from implement through clean-tree
STEP        ATTEMPT  STATUS      REASON
implement   1        superseded  rerun
commit      1        superseded  rerun
clean-tree  1        superseded  rerun

mill#18 is resumable at implement in generation 1; the sessions and the branch are kept
```

**`rerun` keeps the generation and the sessions**: the work before the named
step stands, the branch is the same one, and the implementer's session
resumes with the transcript it already has.
**`restart` does not**: it opens a new generation with new session ids,
destroys the workspace, deletes the branch and closes the pull request
([domain-model.md](domain-model.md) §Restart).

The superseded attempts stay in the ledger with the evidence they produced;
they simply close nothing, which is what moves the run backwards
([ledger.md](ledger.md) Invariant 10). `mill history` shows one
`supersede_step_run` event per attempt, each with reason `rerun` and the uid
that asked.

A run that **failed** is reopened by the same act. Failure is terminal to the
run loop, but a rerun on one is a person overruling the ending, and a span
superseded on a run no claim can take over would strand the node; so the run
goes back to `stopped` holding no lease — the state Invariant 9 admits a
claim on — and the gate and the park reason of the ending it left are
cleared:

```
$ mill rerun mill#18 --from implement
rerun mill#18 run 01M23T3ZQA2ZE8MD2V9ZAEKPZA from implement through clean-tree
STEP        ATTEMPT  STATUS      REASON
implement   1        superseded  rerun
commit      1        superseded  rerun
clean-tree  1        superseded  rerun

mill#18 had ended failed and is live again

mill#18 is resumable at implement in generation 1; the sessions and the branch are kept
```

A run **waiting on a gate** is how a person sends work back: the gate is
taken off the run, and when the run reaches the gate step again it files a new
one about the redone work, on the same branch and the same pull request. A
gate with an `auto` policy is the exception: when the policy holds for the
redone work, the gate closes without asking, as it would have the first time
([prd.md](prd.md) R-21). The old gate stays in skift, and mill never completes
a gate, so one still open blocks the node until a person completes it. `rerun`
names it on its last line, and so does `explain` for as long as it is open:

```
next, complete gate mill#21, so a worker can claim mill#18
```

Do not drop it: a dropped
gate cannot be completed, and it blocks the node until someone removes its
`blocks` edge. Rerun first and complete it second: after the rerun, completing
it approves nothing, but a worker that sees the answer before the rerun acts
on it. A run the circuit breaker **parked** keeps its gate.

A rerun gives the step it names, and every step after it, a fresh set of
`retries`, as answering a park gate gives the parked step one. A workflow's own
`revise` does not.

Naming the gate needs skift, under the same settings as [explain](#explain).
When skift cannot be reached, `rerun` still does its work, and says there may be
a gate to complete.

Two refusals. An `abandoned` run is refused: a later generation has taken the
node, so reviving this one would put two live runs on it
([ledger.md](ledger.md) Invariant 1), and `mill restart` is the verb for a
node in that state. A run a worker is still holding is refused naming the
holder, because superseding a span under a running step would have the worker
close a step the ledger has already put behind it — `mill cancel` it first.
And a `--from` naming a step the run has never attempted is refused naming
the ones it has:

```
$ mill rerun mill#18 --from pr
mill: rerun mill#18: failed_precondition: run 01M23T3ZQA2ZE8MD2V9ZAEKPZA: step
"pr": run has no attempt at that step; it has attempted gather-context,
implement, commit, clean-tree
```

Needs the `operator` role.

## sweep

One pass of the worker's sweep, for a host that only runs `mill run`. It asks
skift about the node of every live run this account left on this host and
ends each run whose node was dropped or completed underneath it, the way a
worker does at start and every `--sweep-interval` ([ledger.md](ledger.md)
§Sweep). The workspace is destroyed, and a failed run's branch and pull
request are closed with the forge credential this shell holds (§Forges).

It does one thing to an open node's run as well: a run left `running` or
`selecting` on a node nobody holds is moved to `stopped`, with a `stopped`
finding, and the next claim resumes it.

```
$ mill sweep
mill#18: run 01M23T3ZQA2ZE8MD2V9ZAEKPZA failed: node dropped underneath the run
sweep: stranded 01M23T3ZQA2ZE8MD2V9ZAEKPZA: failed (mill#18 is dropped; the ledger's step was implement)
sweep: 1 findings recorded
```

A run written to within the last lease TTL, fifteen minutes, is left for the
process that may be driving it. A run whose node could not be read, or whose
branch the forge could not be asked about, is a `failure` line and a non-zero
exit. It is left as it was for the next sweep, and the rest are still swept:
with no forge credential in this shell, a run that chose a workflow is not
ended. A project with no `vcs_url` has no forge to ask, so its runs are ended
and nothing is closed, except a run that had opened a pull request, which
stays (`docs/ledger.md` §Sweep). Nothing schedules this: put it in a timer or a
cron entry on a host that has no worker.

It refuses while a worker on this host answers `--socket`, because two sweeps
of the same runs would race. The worker says which host it is on and not which
account, and it sweeps only its own account's runs. One running as another
user therefore blocks this without sweeping for you; stop it first. Only a
worker inside `mill serve --work` answers there; a separate `mill work`
process is not seen, so stop that one before sweeping by hand.

It prints the skift it asks on stderr first, the one `--skift-socket` or
`--skift-address` names (§Configuration), since a node read from the wrong
skift would decide the wrong run. `--workspace`, `--workspace-dir`,
`--sandbox-root`, `--forge` and `--config` find what the runs left, as they do
for a worker. Needs the service's own
role, as `mill run` does.

## workspace show

Where a run's files are on this host and what state they are in. A workspace
is destroyed when its run ends well and retained while the run is waiting or
parked, so that the worker that resumes it — or the human inspecting it —
finds the tree intact ([domain-model.md](domain-model.md) §Workspace).

```
$ mill workspace show mill#18
mill#18 run 01M23T405PB1AG13CAJBN37V0F
  path      /var/lib/mill/workspaces/01M23T405PB1AG13CAJBN37V0F/checkout
  branch    mill/mill-18
  head      7317601c9fcee24e64526c838dbcbac147a3deed
  tree      clean
  socket    /var/lib/mill/workspaces/01M23T405PB1AG13CAJBN37V0F/ws.sock (absent)
  retained  the run is parked for a human
```

`tree` is what `git status` says: `clean`, or `dirty (n changed)`, which is
the same question the `clean-tree` check asks. Mill asks it of its own copy of
the repository, beside the checkout: the checkout's `.git` is the session's,
so run git in `path` only if you trust what ran there
([sandbox.md](sandbox.md) §Verbs). `socket` is present while a
worker holds the workspace open and absent once it has let go. `retained` is
the run's own status, which is the whole of the rule.

Nothing is opened to answer this: no socket is bound, no branch is checked
out, no signing key is made. This host's workspaces only — a run worked
elsewhere has nothing here to show.

## workspace clean

Remove the checkouts of runs that have ended: `done`, `failed`, or
`abandoned`. A run that is selecting, running, waiting or parked keeps its
workspace whatever its age, because that is what its resume attaches to.

```
$ mill workspace clean --dry-run
RUN                         NODE     STATUS  PATH                                      ACTION
01M23T408J5TXTB7FM2JJ0H3BE  mill#12  done    /var/lib/mill/workspaces/01M23T408J5T…3BE  would remove

$ mill workspace clean --older-than 7d
RUN                         NODE     STATUS  PATH                                      ACTION
01M23T408J5TXTB7FM2JJ0H3BE  mill#12  done    /var/lib/mill/workspaces/01M23T408J5T…3BE  removed
```

The ledger decides, not the directory. A directory whose run the ledger holds
no ended row for is left alone, because deciding it is rubbish needs a record
that says so; `--older-than` narrows further to runs that ended longer ago
than the window. `--dry-run` lists and removes nothing.

The mill's signing key lives above the run directories and survives a clean:
it is the account's, not any run's.

Needs the `operator` role.

## image ls

Which image subvolumes this host holds (`docs/sandbox.md` §Images): the
derived digest, the base it derives from, the packages over the base, when
it was built, and when a machine last booted it. Least recently used first,
which is the order `prune` takes them in.

```
$ mill image ls
DIGEST        BASE          PACKAGES                BUILT                 LAST BOOT
7d3a1f0c9b2e  base          -                       2026-09-04T03:12:09Z  2026-09-10T22:41:07Z
599b7919d9a1  7d3a1f0c9b2e  libpq-devel,vips-devel  2026-09-05T14:02:51Z  2026-09-11T06:35:20Z
```

`base` in the second column is the base's own subvolume, the one a run
boots when its repository declares no packages or its derived build failed.
The subvolumes live under `--machines-dir` (`/var/lib/machines`); the base is
named by `--image-registry` and `--image-repository` (`harbor.tailcbcc0e.ts.net`
and `mill/base`, or the file's `image-registry` and `image-repository`), which
every `image` subcommand takes.
`+nested` after a package list marks the nested variant (docs/sandbox.md
§"Derived images"): the same packages with `agent`'s sudo baked in, a
subvolume of its own.
The listing is the worker's records under `<sandbox-root>/images`, each
checked against the subvolume it names; a record whose subvolume is gone is
not shown. The subvolume directory is root's, so the check goes through
`sudo`; `--sudo none` on a host where it is not.

## image prune

Eviction with images as the only victims (`docs/sandbox.md` §Eviction):
remove the image subvolumes whose last boot — or build, when nothing has
booted them — is older than the expiry (30 days, or `--expiry`, or the
configuration's `image-expiry`); then, while free space on the sandbox
volume is below the high watermark, the least recently booted until it is
above the low one. Each removal is printed with its reason.

```
$ mill image prune --dry-run
DIGEST        PACKAGES     LAST BOOT             ACTION        REASON
599b7919d9a1  libpq-devel  2026-08-01T06:35:20Z  would remove  unused for 41d, past the expiry of 30d

$ mill image prune
DIGEST        PACKAGES     LAST BOOT             ACTION   REASON
599b7919d9a1  libpq-devel  2026-08-01T06:35:20Z  removed  unused for 41d, past the expiry of 30d
```

`--dry-run` lists what expiry would take; the watermark pass reads free
space and cannot be rehearsed. The watermarks are `--high-watermark` and
`--low-watermark`, as `cache prune` takes them. Each removal holds the image's build lock,
so a provision ensuring the same digest either finds the subvolume or
rebuilds it. A running machine's root is an ephemeral snapshot of its own
and is untouched by the source going. `mill cache prune` is the same
eviction over lineages and images both.

## image build-base

Build the base image from `images/base` — `--context` names another
directory holding a Containerfile — by `podman build` on this host, outside
any machine, the one place mill runs a container there; tag it
`<registry>/mill/base:<today>` and `:latest`, and with `--push` publish
both. The push presents the Harbor robot credential, one line of
`robot:secret` from `$CREDENTIALS_DIRECTORY/harbor-robot` or
`--robot-credential-file`, over podman's stdin and never its command line.

```
$ mill image build-base --push
pushed harbor.example/mill/base:2026-09-11
pushed harbor.example/mill/base:latest
digest sha256:7d3a1f0c9b2e…
```

`contrib/systemd/mill-image-build.timer` runs it weekly. The worker
resolves `:latest` to a digest at each provision, so a pushed base takes
effect on the next run; `base-image` in the configuration file — a tag or
a digest — is the rollback.

## cache ls

Which cache lineages this worker holds (`docs/sandbox.md` §Caching): the
scope — `global`, or `repo/<repo-id>` — the name, the generations on disk,
the latest generation's `du -s` estimate at promotion, when a run last
restored it, and a flag: `over-cap` when the latest estimate exceeds the
scope's cap, `reset` when the last promotion emptied a global lineage for
exceeding its cap. Global lineages first, then by repository and name.

```
$ mill cache ls
SCOPE                              NAME      GENERATIONS  LATEST SIZE  LAST RESTORED         FLAGS
global                             go-mod    3,4          1.2G         2026-09-11T06:35:20Z  -
global                             mise      2,3          640M         2026-09-11T06:35:20Z  -
repo/gitlab.com-ivy-mill-1a2b3c4d  go-build  7,8          2.7G         2026-09-11T06:35:20Z  -
```

The listing is the directory tree under `<sandbox-root>/cache` and each
lineage's `manifest.json`, never `btrfs subvolume list`, which needs root.
The caps are `--global-cap` and `--repo-cap`, or `cache-global-cap`,
`cache-global-caps` (per global lineage name) and `cache-repo-cap` in the
configuration file; the global ones are what a promotion is measured
against, the repo one is only the flag — `over-cap` on a repo lineage is
advisory, and nothing acts on it. `evicted` marks a repo lineage eviction
emptied; the flag clears at its next promotion.

## cache prune

Eviction (`docs/sandbox.md` §Eviction), the pass the worker runs at start
and — the watermarks alone — after each promotion, for
`contrib/systemd/mill-cache-prune.timer` to run daily. Two passes, in
order:

1. **Expiry.** Every repo-scoped lineage not restored within the expiry
   (`--expiry`, or `cache-expiry`, 30 days) and every image subvolume not
   booted within it (`--image-expiry`, or `image-expiry`, else the same)
   is deleted whatever the free space.
2. **Watermarks.** When free space on the sandbox volume — `statfs`, the
   truth; never the manifests' size estimates — is below the high
   watermark, repo-scoped lineages and images are deleted least recently
   used first until free space is above the low watermark. After each
   deletion the volume is synced and free space re-read, so eviction
   stops as soon as it can. The watermarks are `--high-watermark` and
   `--low-watermark`, or `cache-high-watermark` and `cache-low-watermark`
   in the configuration file — a share of the volume such as `10%` or a
   size such as `50G`; `10%` and `20%` unless set. Eviction starts below
   the high one and stops above the low one, so the low watermark is the
   larger amount of free space.

Global lineages are bounded by their caps and never evicted. A run in
flight is never affected: its copies are snapshots of their own, and one
whose lineage was evicted promotes into a fresh lineage.

```
$ mill cache prune
KIND     NAME                                                  LAST USED             PASS       REASON
lineage  repo/gitlab.com-ivy-oldrepo-9f8e7d6c/go-build gen-3,4  2026-08-01T06:35:20Z  expiry     unused for 41d, past the expiry of 30d
image    599b7919d9a1                                          2026-08-02T11:02:44Z  expiry     unused for 40d, past the expiry of 30d
lineage  repo/gitlab.com-ivy-mill-1a2b3c4d/go-build gen-7,8    2026-09-01T06:35:20Z  watermark  free space 9.1G below the high watermark 10% (12G of 120G); least recently used
free 26.4G of 120G (high watermark 12G, low 24G)
```

Nothing to evict prints `nothing to evict under <sandbox-root>/cache` and
the free-space line. The image side reads `--machines-dir` and goes through
`sudo`, as `image prune` does; `--sudo none` on a host where the image
directory is the caller's.
An eviction that fails part way prints what it deleted before the error.

## Configuration

A worker's settings are the long tail of a systemd `ExecStart` line, so they
may live in a file: `$MILL_CONFIG`, else `$XDG_CONFIG_HOME/mill/config.yaml`,
else `~/.config/mill/config.yaml`, else — when the account has none and the
package installed one — `/etc/mill/config.yaml`, or whatever `--config`
names. Its keys are
the long flag names, with the exceptions the table spells — `env_mode`,
`notify_command`, `claim_command`, `nested_repos`, `skift_checkout` and
`model_credential_minted` are written the way the deployment that sets them
writes them. A flag always wins: the file is consulted only for a flag the
command line left alone. A file that is not there is not an error; a file
named by `--config` or `$MILL_CONFIG` and not there is.

**A key the table does not list is ignored**, silently: the file is decoded
into the settings the binary knows and nothing else is looked at. So
`nested-repos`, `skift-checkout` or `model-credential-minted` with hyphens
set nothing and say nothing — the underscore is the whole spelling of those
three — and `mill doctor`'s gateway probe warning that
`model_credential_minted` *is not set in the configuration file* under a
file that names the date is the first sign of a misspelt key.

Which command reads which key is a matter of which flags it declares, since
a key fills the flag of the same name, and of whether it reads the file at
all. The mechanism is one: `bindWorkFlags` declares the worker's flags —
`--config` and `--socket` among them — on `work` and on `serve` alike, and
`applyConfig` fills in every one the command line left alone. `run` declares
no `--config`: it reads the file for the two socket keys and nothing else.
A key with no flag of its own — the machine backend's — is the file's alone,
and is read whenever the file is.

**`socket` and `skift-socket` reach every command that dials.** The
readers, `doctor`, `run`, `cancel`, `rerun`, `restart`, `workspace`,
`workflow`, `mcp`, `work` and `serve` resolve each socket through one
resolver, in one order: the flag, then the variable (`$MILL_SOCKET`,
`$SKIFT_SOCKET`), then the file's key, then the default
(`$XDG_RUNTIME_DIR/mill/mill.sock` or `/run/mill/mill.sock`, and
`/run/skift/skift.sock`). A command with no `--config` of its own reads the
file at the default location. The file sits *below* the environment on
purpose: a deployment that sets `MILL_SOCKET` on a unit or a plugin
registration keeps reaching the service it named whatever a file on the host
says, while a host whose file names the paths — a Mac reaching a daemon
through forwarded sockets — needs no variable at all. The table below shows
the keys under `run` for that reason; the commands it does not have a
column for honour them the same way.

The table is hand-kept, and a spec in `internal/cli` renders the same table
from the commands' declared flags and asserts the two are the same, so a
flag added or removed without this table changing is a failing spec.

| Key | `run` | `work` | `serve --work` |
|---|---|---|---|
| `socket` | yes | yes | yes |
| `skift-socket` | yes | yes | yes |
| `skift-address` | yes | yes | yes |
| `project` | | yes | yes |
| `label` | | yes | yes |
| `concurrency` | | yes | yes |
| `ttl` | | yes | yes |
| `heartbeat` | | yes | yes |
| `workflow` | | yes | yes |
| `tier` | | yes | yes |
| `workflow-dir` | | yes | yes |
| `workflows-root` | | yes | yes |
| `sidecar` | | yes | yes |
| `origin` | | yes | yes |
| `ref` | | yes | yes |
| `forge` | | yes | yes |
| `identity` | | yes | yes |
| `name` | | yes | yes |
| `workspace-dir` | | yes | yes |
| `workspace` | | yes | yes |
| `sandbox-root` | | yes | yes |
| `machines-dir` | | yes | yes |
| `image-registry` | | yes | yes |
| `image-repository` | | yes | yes |
| `base-image` | | yes | yes |
| `image-build-budget` | | yes | yes |
| `image-expiry` | | yes | yes |
| `cache-global-cap` | | yes | yes |
| `cache-global-caps` | | yes | yes |
| `cache-repo-cap` | | yes | yes |
| `cache-expiry` | | yes | yes |
| `cache-high-watermark` | | yes | yes |
| `cache-low-watermark` | | yes | yes |
| `retention` | | yes | yes |
| `retention-projects` | | yes | yes |
| `skill-dir` | | yes | yes |
| `sidecar-dir` | | yes | yes |
| `workflow-copy-dir` | | yes | yes |
| `run-state-dir` | | yes | yes |
| `proxy` | | yes | yes |
| `no-proxy` | | yes | yes |
| `nested_repos` | | yes | yes |
| `skift_checkout` | | yes | yes |
| `scratch-namespace` | | yes | yes |
| `scratch-budget` | | yes | yes |
| `log-dir` | | yes | yes |
| `env_mode` | | yes | yes |
| `notify_command` | | yes | yes |
| `claim_command` | | yes | yes |
| `gateway` | | yes | yes |
| `gateway-listen` | | yes | yes |
| `gateway-upstream` | | yes | yes |
| `model-credential-file` | | yes | yes |
| `mcp-servers` | | yes | yes |
| `rates` | | yes | yes |
| `work` | | | |
| `model_credential_minted` | | | |

`work` is parsed and read by nothing: the worker in a `serve` process is
turned on by `--work` and only by it. `model_credential_minted` is read by
`mill doctor` and `mill mcp`'s doctor tool, not by a worker. Other commands
read the file for their own keys — `doctor`, `cache` and `image` for the
sandbox and cache settings, `mcp` for the credential's age — and are outside
this table.

**`claim_command` decides when the worker takes work.** A worker (`work`, or
`serve --work`) with one set, or with `--claim-command`, runs it before every
claim, including before it picks its own unfinished runs back up after a
restart.

```yaml
claim_command: /etc/mill/may-claim
```

The command reads one JSON object on standard input, which is then closed. It
does not have to read it
([input schema](schemas/claim-command-input.schema.json)):

```json
{"event": "claim", "projects": ["mill"], "labels": [], "running": 1}
```

| Field | Meaning |
|---|---|
| `event` | `claim` before claiming new work, `resume` before a restarted worker picks its own run back up |
| `projects` | The projects the worker claims from. Empty is every project |
| `labels` | The labels a node must hold to be claimed. Empty is any node |
| `running` | How many runs this worker has in flight |

It answers with its exit status, and may say more on standard output:

| Exit | Standard output | The worker |
|---|---|---|
| `0` | empty, or text with no line starting `{` | claims |
| `0` | text, then a line starting `{` | waits, and logs why |
| `0` | a JSON answer with `"decision": "claim"` | claims |
| `0` | a JSON answer with `"decision": "wait"` | waits |
| `0` | starts with `{` and is not a JSON answer: invalid, longer than 8 KiB, or a `decision` that is missing or unknown | waits, and logs why |
| `75` | anything | waits; the reason is the JSON answer's `reason`, else the first line |
| anything else, or no answer within 30s | anything | waits, and logs the failure with the first line of standard error |

A worker that waits asks again after 30s. A JSON answer is the whole of
standard output, so send anything else to standard error
([output schema](schemas/claim-command-output.schema.json)):

```json
{"decision": "wait", "reason": "new work waits until 20:00"}
```

A reason is cut to its first line and 1 KiB, with control characters removed.

Exit statuses are enough on their own:

```sh
#!/bin/sh
load=$(cut -d' ' -f1 /proc/loadavg)
if [ "${load%.*}" -ge 8 ]; then
  echo "load is $load"
  exit 75
fi
```

A JSON answer says why without a special status. This one holds new work
during the day and lets a restarted worker finish its own:

```sh
#!/bin/sh
event=$(jq -r .event) || exit 1
hour=$(date +%H)
if [ "$event" = claim ] && [ "$hour" -ge 8 ] && [ "$hour" -lt 20 ]; then
  echo '{"decision": "wait", "reason": "new work waits until 20:00"}'
fi
```

**Compatibility.** A later mill may add input fields and `event` values, so a
script ignores what it does not know. Mill ignores answer fields it does not
know. The meaning of an existing field, `decision` or exit status does not
change.

The command is split on spaces and run with no shell, in the worker's own
environment. Redirect the output of anything it backgrounds
(`>/dev/null 2>&1`), or the worker waits on that process until the 30s run
out. `mill doctor` runs it once too, with a `claim` event and empty filters,
so it must be safe to run at any time. It sees no work order and picks
nothing. A claim waits up to `--wait` (a minute) for work, so a node can be
claimed that long after the command said yes. A run already in flight is not
paused. Under `serve --work`, `mill status` shows
`worker state: waiting-on-claim-command` and the reason; a standalone
`mill work` prints the reason when it starts waiting.

**skift is reached by a socket or by an address.** A skift on another host,
over a tailnet, is reached at an `http` or `https` URL, set with
`--skift-address`, `$SKIFT_ADDRESS` or the file's `skift-address`. The
variable is the one skift's own CLI reads; its flag is `--address` and its
file's key `address`. Mill sends no credential over it: skift identifies a
remote caller by its tailnet node, so that node must be bound to a principal
on the skift it reaches. Mill prints the address it uses, so one carrying a
username, a password, a path, a query or a fragment is refused, and the
refusal does not repeat it. The socket and the address are one setting spelled
two ways, so the same four rungs settle them: whichever is set at the higher
rung wins and the other is ignored.

Two pairs are refused instead, with an error that names both, because
guessing wrong would claim from another backlog:

- **Both at the same rung.**
- **`$SKIFT_ADDRESS` over the file's `skift-socket`.** skift's own CLI reads
  that variable, so a shell may export it for `skift` on a host whose file
  pins mill to a socket. Versions of mill before `skift-address` ignored it.

A flag settles either one. An empty flag unsets its setting, the variable and
the file's key included: `--skift-address=` ignores `$SKIFT_ADDRESS`, and
`--skift-socket=` leaves the address, or the default socket when there is none.

Every command that dials skift refuses: `run`, `work`, `serve --work`,
`restart`, `rerun`, `sweep`, `explain`, `doctor` and `mcp`, which exits before it serves a tool.

skift's own CLI settles them differently: there an address from any source
beats a socket from any other, an explicit `--socket` included
([steading-ai/skift#199](https://github.com/steading-ai/skift/issues/199)).
The same environment can therefore take `skift` to the address and leave mill
refusing.

| Socket set at | Address set at | Dials |
|---|---|---|
| the default | nowhere | the default socket |
| flag, variable or file | nowhere | the socket |
| the default | flag, variable or file | the address |
| flag | variable or file | the socket |
| variable | file | the socket |
| file | flag | the address |
| file | variable | refused, naming both |
| variable | flag | the address |
| flag, variable or file | the same rung | refused, naming both |

`run`, `work` and `serve --work` log the skift they resolved before they claim
anything (`claiming from skift`), and `restart` names it too. A bare `serve`
and `mcp --describe` never dial skift, so they neither resolve nor refuse these
settings.

`internal/cli/sockets_internal_test.go` holds this table as specs.

`workflows-root` is a directory of workflow subdirectories — each a
`workflow.yaml` beside a `skills/` directory, the same shape `mill workflow
push` accepts — that `mill serve`, bare or `--work`, pushes at every start,
the same load-validate-store `mill workflow push` runs by hand, so a
deployed change reaches a run once the process holding it restarts and
never needs a person to push it (§"workflow list"). It is declared on
`work` too, the way every worker flag is declared on both commands, but
only `serve` acts on it at startup: a standalone worker pushes nothing.
Re-running it at every start
is what covers a directory that changed since the last one: pushing
unchanged files stores nothing new, the way `mill workflow push` always
has. A directory under the root with no `workflow.yaml` is skipped rather
than refused; one the loader refuses fails the start, naming the workflow
and the step, before the socket is bound, rather than leaving the version
already stored silently in service. `mill doctor`'s `workflows` probe
(above) reads the same setting to compare disk against store without
pushing.

`mcp-servers` is a map of name to `{command, args, env, global}`: an MCP
server this host starts as a stdio child for a skill step's session. A
server with `global: true` is mounted on every step; the rest are mounted
only on a step whose `harness.claude.mcp` option names them
(`docs/domain-model.md` §Step). `work` and `serve --work` read it and fold
it into the run's catalog beside a workflow's own `mcp-servers`, which has
the same shape without `global` and is refused at `mill workflow push` if a
name collides with the host's; `mill run` reads none of it, since it runs no
worker to mount servers from. `mill doctor`'s `mcp` probe (above) reads the
same map to prove each configured server actually answers.

`rates` is a map of model id to `{input, output, cache_read, cache_write}`,
dollars per million tokens: the table `status`, `inspect` and `cost` price
usage totals with at query time (`docs/ledger.md` §usage). A model the map
does not name gets no `USD` figure, never `$0.00`. An empty or absent
`rates` falls back to the packaged default at `/usr/share/mill/rates.yaml`;
naming even one model in the file turns the fallback off entirely, so a
deployment overriding one rate must repeat every model it still wants
priced.


## Forges

A run delivers to the repository its skift project names in `vcs_url`, and
the forge is read off that URL's host: `github.com` is GitHub, and any other
host is a GitLab, because a self-hosted GitLab has no name the mill could
recognise. `forge` in the configuration file — `--forge` on `run`, `work`
and `doctor` — names the adapter outright, `github` or `gitlab`, for a
repository whose host says the wrong thing. A value that names neither stops
the worker at startup:

```
mill: --forge: forge: "gitbucket" is not a forge this mill has an adapter for: github, gitlab
```

The credential is the same pair on either forge, never a flag, so it
reaches no process listing. The token is read from the credential store
first and the environment second:

| Source | What it is |
|---|---|
| `$CREDENTIALS_DIRECTORY/forge-token` | The token, as systemd delivers it: `ImportCredential=forge-token` on the unit finds `/etc/credstore/forge-token` (or the encrypted `/etc/credstore.encrypted/forge-token`), and `LoadCredential=forge-token:<path>` names a file outright, beside the gateway's `claude-oauth` (`docs/sandbox.md` §Credentials). The token then enters no environment at all, which is what the store exists for. A file that is delivered and empty, or cannot be read, is an error rather than a fall-through |
| `MILL_FORGE_TOKEN` | The token, when the store holds no `forge-token`: a laptop exports it, and `/etc/mill/env` may still carry it. Every API call and every git command the mill makes against the forge is authenticated with the token, minted per request through the credential helper `internal/forge` installs, so it appears in neither a remote URL nor argv |
| `MILL_FORGE_USER` | The username git is given beside the token. GitLab wants a placeholder and the default `mill` is one; GitHub ignores it |

`mill doctor`'s `forge` probe says which of the two the token came from.

### GitHub

GitHub is one host, so nothing about it is configured but the token. The
mill delivers as the person: a GitHub App needs an organisation
administrator to install it, and the people this serves are engineers who
are not administrators of the organisations they work in. The token is
one of:

- **The OAuth token the `gh` CLI holds.** `gh auth token` prints it after
  `gh auth login`, and it is sufficient: its `repo` scope covers every
  permission below. `MILL_FORGE_TOKEN="$(gh auth token)" mill doctor` is
  the whole of the setup on a laptop.
- **A fine-grained personal access token**, for a public repository only,
  made at https://github.com/settings/personal-access-tokens for the
  repositories the mill delivers to, with exactly these permissions:

| Permission | Access | Used for |
|---|---|---|
| Contents | read and write | clone the repository, push the run's branch, delete it after the merge |
| Pull requests | read and write | open the pull request, comment on it, merge it or close it |
| Commit statuses | read | read the commit statuses on the run's head |
| Metadata | read | read the repository's default branch and merge settings; GitHub grants it with any other |

A fine-grained token does not serve a private repository. A delivery reads
the check runs on the run's head, and GitHub
[does not let a fine-grained token call the Checks API](https://docs.github.com/en/authentication/keeping-your-account-and-data-secure/managing-your-personal-access-tokens#fine-grained-personal-access-tokens-limitations):
the token page has no such permission to grant. On a public repository
check runs need no permission. Where they cannot be read, the probe fails
and so does `status` evidence, even when every commit status is green,
because a check run the token cannot see may be red. Use the `gh` token
there, a classic personal access token with the `repo` scope, or a GitHub
App's installation token.

An installation token needs the permissions in the table and **Checks:
read**, which an App can be granted. GitHub expires it an hour after it is
made and the mill does not mint another. The mill reads
`$CREDENTIALS_DIRECTORY/forge-token` again for every call, so whatever minted
the token can replace that file before the hour is up; otherwise GitHub
refuses every call a run makes after it. GitHub does not tell the token which
App it belongs to, so the probe reports it as a GitHub App installation
without naming it.

The table is the list `internal/forge/github` probes against, and a spec
holds the two to the same words. A run that changes a file under
`.github/workflows/` needs **Workflows: read and write** as well; nothing
else does, so it is not in the list.

`mill doctor`'s `forge` probe reads, with the token, everything a delivery
reads — the account, the repository, its default branch, the checks and
statuses on that branch's head, its pull requests — and reports the account
it authenticated as and where the token came from. A token GitHub no longer
honours fails the probe naming the token's source and the remedy; a token
that lacks one of the reads fails naming the permission, and where to grant
it or which token to use instead. A write is proven only by writing, and the
push is the first write a run makes, before any session is spent.

A pull request merges by the method the repository allows, in the order
GitHub's own button offers them — a merge commit, else a squash, else a
rebase — and a merge GitHub declines for the repository's own reasons is
reported in GitHub's words and not retried.

### GitLab

A personal, group or project access token with the `api` scope, or an OAuth
token, on the self-hosted GitLab the project's URL names.

## Identity

Identity on the store's socket is the peer uid, mapped by configuration to a
role ([architecture.md](architecture.md) §"Identity and credentials"). There
is no token scheme and nothing in a request body says who sent it.

| Role | May |
|---|---|
| the service's own uid | Everything, including writing the record of a run |
| `operator` | Read and operate: `cancel`, `rerun`, `restart`, `workflow push`, `workspace clean` |
| `reader` | Read |

A `reader` calling `cancel` or `rerun` is refused naming the role; a uid the
map does not name is refused as unauthenticated. `mill mcp` inherits whatever
the account it runs as holds: what a session may do is decided by the unix
account, not by anything the session says.

`workspace clean` removes directories and asks the store nothing, so there is
no write for the role map to refuse. `mill mcp` asks `WhoAmI` — a read, which
every role holds — and applies the same answer: a `reader` calling
`workspace_clean` is refused naming the role, exactly as it is refused
`rerun`. `workspace show` and `workflow show` are reads and are not.

## mcp

The same tools as a stdio MCP server, one JSON-RPC message per line, for a
Claude Code session or a thicket agent. Registered the way skift's is:

```json
{
  "mcpServers": {
    "mill": { "command": "mill", "args": ["mcp"] }
  }
}
```

The tool names are the CLI's verbs, with the two-word ones spelled with an
underscore: `workflow_list`, `workflow_show`, `workspace_show`,
`workspace_clean`. Arguments are the flags:
`{"run": "mill#18", "view": "full"}`. A misspelt argument is reported rather
than ignored.

`doctor` is among them, read from the deployment's configuration file for
the settings that have no argument (`model_credential_minted`, the
watermarks), so a session asked why a host is sick reads the same ten lines.
`cache` and `image` are not: they answer about subvolumes on this host's
volume and go through `sudo` for the image directory, which is nothing a
session should drive; an operator runs them from a shell or lets the timers
(`contrib/systemd/mill-cache-prune.timer`, `contrib/systemd/mill-image-build.timer`)
run them. `run`, `restart`, `workflow push` and `workflow pull` are absent
for the reasons `mill mcp --help` gives.

`initialize` returns instructions telling a session what mill is, how a run is
named, what the views mean, and that a gate is a person's to answer. Reading
them is enough to use the rest.

The socket resolves as it does for every other face: `--socket`, then
`$MILL_SOCKET`, then the configuration file's `socket`, then
`$XDG_RUNTIME_DIR/mill/mill.sock`, then `/run/mill/mill.sock`
(§Configuration). The environment variable is what a plugin has, since a
registration is a command line fixed at install time and not one an operator
edits per host; the file is what a host has when nothing sets a variable.

`mill mcp --describe` prints the tool list as JSON — name, description and
input schema, exactly what `tools/list` answers — and connects to nothing. It
is how the plugin's reference document is checked against the server it
documents.

```
$ mill mcp --describe | jq -r '.tools[].name'
status
inspect
explain
…
```

## When a tool cannot start

Two of mill's paths bind a unix socket, and a unix socket path has a hard
limit the kernel enforces: `sun_path` holds 108 bytes on Linux, including its
terminator, so 107 is the longest path that can be bound. Over it, `bind`
answers `invalid argument`, which names neither the path nor the length nor
the limit.

Both are checked before anything else happens, and the refusal names all
three.

| Path | Checked by | Before |
|---|---|---|
| `mill serve --socket` | `mill serve` | The migrations and the bind |
| `<workspace-dir>/<run>/ws.sock` | `mill run`, `mill work` | The claim, the lease and the clone |

```
$ mill serve --socket /home/mill/a/very/long/path/.../mill.sock
mill serve: --socket: socket: /home/mill/…/mill.sock is 121 bytes long, and a
unix socket path can be at most 107 (the kernel's sun_path holds 108 bytes
including its terminator): use a shorter path
```

The workspace one is the expensive one to find late: its path is derived from
`--workspace-dir` and the run's id, so without the check it fails on the bind
after the node has been claimed and its repository cloned.

## The plugin

`plugin/mill` is how a session picks these tools up the way it picks up
skift's ([prd.md](prd.md) R-56). It carries three things:

| Path | What it is |
|---|---|
| `plugin/mill/.mcp.json` | the registration: a `mill` server, run as `mill mcp` over stdio |
| `plugin/mill/skills/mill/SKILL.md` | when to reach for which tool, the role rules, and the rule that a session wanting work done files a skift node |
| `plugin/mill/skills/mill/references/tools.md` | every tool with its arguments and an example response |

The reference is checked against the binary rather than maintained beside it:
a spec compares the `## <tool>` sections with `mill mcp --describe` and fails
when they disagree about which tools exist.

### Into a Claude Code session

```sh
claude plugin marketplace add ./plugin       # from a checkout of this repo
claude plugin install mill@mill
```

Restart the session, or start a new one, and `/mcp` lists the `mill` server.
While working on the plugin itself, `claude --plugin-dir ./plugin/mill` reads
the tree directly and skips the install cache, which is keyed by the version
in the two manifests. `plugin/mill/README.md` has the rest.

The registration passes no `--socket`, so a session reaching a service
anywhere but the default path is started with `MILL_SOCKET` in its
environment. It is also what a session's role follows from: the server runs as
whatever account started the session, and the store maps that uid.

### Into thicket's agent provisioning

A thicket agent is an account on a host, declared in thicket's roster — [`agents.yaml`](https://github.com/steading-ai/thicket/blob/main/agents.yaml) at the repository root, whose schema is `packages/roster/src/schema.ts`. That file is what an operator edits, and it fixes the two things that decide whether mill's tools are reachable: `user`, the unix account whose uid the role map must name, and `workspaces`, the directories a conversation binds to.

The roster has no field for a plugin. Thicket's executor passes the SDK its
own toolbelt server and leaves `settingSources` unset, so a session loads the
filesystem settings of the account it runs as: installing the plugin into that
account — `claude plugin install mill@mill` as the roster's `user`, or a
`.mcp.json` in the bound workspace — is what puts the tools in front of the
agent today. Carrying a plugin list in the roster is thicket's to add, and
this repository does not edit thicket.

Two things to get right on the host, both administrative rather than
configurable from here:

- The agent's uid must be in mill's role map, or every call is refused as
  unauthenticated. `operator` if it should be able to `cancel`, `rerun` or
  `workspace clean`; `reader` otherwise.
- `MILL_SOCKET` must be in the agent's environment when the service is not on
  the default path. A thicket agent runs as its own account, so
  `$XDG_RUNTIME_DIR` is its own, not the mill's.

An agent that reaches the tools should still not be asked to run work: `run`
is not exposed, and a session that wants something built files a skift node
([prd.md](prd.md) R-55).
