---
status: accepted
date: 2026-12-15
---

# Git never runs in a checkout a session wrote

## Context and Problem Statement

The git verbs and the merge gate's catch-up run on the host, with the mill's signing key and forge credential, so that neither enters the machine a session works in ([Sandbox §Verbs](../sandbox.md#verbs)). They used to run git in the run's checkout. A session writes all of that checkout, `.git` included, and git obeys the repository it runs in: its config, the links in `.git` and its refs decide where git sends the push and the credential with it, which programs it runs and which files it reads and writes on the host, and what it says history is, which the push's signature check relies on.

Turning off hooks and a few config keys with `-c` closed some routes and left the rest. The keys that matter are many and new git versions add more, and most of the routes above are not config at all.

How should the host run git on a repository whose `.git` it cannot trust?

## Decision Drivers

- The machine backend is meant to be a boundary: nothing a session writes may run code on the host, read the mill's secrets or publish what the mill did not sign
- The session keeps running while a verb works, so anything checked first and used after can be swapped in between
- Verbs keep git's own behavior: merges, signing, submodules, SHA-256 repositories
- The local backend runs sessions as the mill's account and isolates nothing more; the decision need not change that

## Considered Options

1. A repository of the mill's own beside the checkout, which a verb copies into and back out of
2. Deny the dangerous config keys and links, checked before each verb
3. Run git inside the machine, with the credential passed in
4. A git library in place of the git binary

## Decision Outcome

Chosen option: **a repository of the mill's own beside the checkout**. Each checkout gets `.mill-<name>` next to it, which no machine binds. A verb copies in a fixed list through an `os.Root` on the checkout, runs git there under the mill's configuration alone, and gives back through the same root what the checkout lacks, judged against the checkout itself, so a verb that refused to write back or a mill stopped partway leaves nothing missing. Config, hooks, alternates, grafts, replace refs and remote-tracking refs are never read. Objects are stored under the hash of their content. The push check trusts only the remote-tracking refs the mill's own clone and fetches wrote. [Sandbox §Verbs](../sandbox.md#verbs) has the details, shallow history included.

### Consequences

- **Good**: A session cannot change what git does, only what it is given: the files and history the mill copies, by name.
- **Good**: The routes are closed by what is copied, not by a list of what is refused, so a config key a new git adds is closed already.
- **Bad**: Git LFS through `git lfs install --local` stops working: its filters and hooks live in the files the verbs no longer read. Support for LFS would have to be the mill's own.
- **Bad**: A second copy of the objects and work tree on disk, and each verb copies what changed: in a 14,367-file checkout, `git.status` about 0.4 s instead of 70 ms, and the first verb of a run about 2 s ([Sandbox §Verbs](../sandbox.md#verbs)).
- **Bad**: The checkout's own settings, `core.autocrlf` and `core.fileMode` among them, no longer apply, and neither do the hooks v0.2.0 ran.
- **Bad**: A verb that finds the session changed the branch, index or merge state while it ran refuses to write back, and the session calls it again.
- **Neutral**: One git still reads the checkout itself, `ls-files`, to list its files. It opens only `.gitignore` files and is killed after a minute, since an open of a pipe there never returns.
- **Neutral**: The local backend is unchanged as a boundary. Its sessions can write the mill's repository directly.

## Rejected Options

### Deny the dangerous keys and links

- **Good**: Small, and git runs where it always did.
- **Bad**: A deny list is only as good as the last git release someone read, and links, alternates, index entries and refs are not config. Checking before a verb leaves the session time to swap things after.

### Run git inside the machine

- **Good**: Whatever git obeys, it obeys as `agent` in the machine.
- **Bad**: The signing key and the forge token would have to enter the machine, which is the thing the sandbox exists to prevent, and the local backend has no machine.

### A git library

- **Good**: No program reads config it was not given.
- **Bad**: A second implementation of merges, signing and submodules to keep in step with git, and it still reads the session's files and refs unless it copies them, which is this decision with more code.

## More Information

Related: [ADR-012](012-workspace-exec-is-the-chokepoint.md), since host git still spawns through the workspace's execer, and [ADR-018](018-a-runs-sandbox-is-a-systemd-nspawn-machine.md), whose "no credential in the machine" this keeps true for git.

## Addendum (2026-12-15): what this boundary is for

[ADR-018](018-a-runs-sandbox-is-a-systemd-nspawn-machine.md) sets the threat model: containment, not an adversary, until multi-tenancy. This record stays inside that. It keeps a session that goes wrong (a mistake, a bad instruction, something it read and believed) away from mill's credentials, which a session is never supposed to hold ([core principle 9](../core-principles.md#9-a-session-never-sees-a-credential-it-could-keep)).

It doesn't make mill safe for untrusted repositories or work. An `nspawn` machine shares the host's kernel, so don't run those through mill. Running them is a job for a VM, which is still ahead ([Roadmap](../roadmap.md)). Where the decision drivers above call the machine backend a boundary, read it as that goal of containment.
