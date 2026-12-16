# Security

## Threat model

Mill's model today is containment, not an adversary, until it has more than one tenant ([ADR-018](docs/adrs/018-a-runs-sandbox-is-a-systemd-nspawn-machine.md)). The machine backend keeps a session that goes wrong (a mistake, a bad instruction, something it read and believed) away from the host and from mill's credentials.

It isn't built to run untrusted repositories or work on any backend. The local backend doesn't isolate sessions from mill at all.

## Reporting

Open an issue. Say who can do what, what they need first, and how you showed it. If it breaks containment as described above, say so.

If you found a real credential exposed, don't paste it. Tell a maintainer directly.

This changes when mill takes on untrusted work: that needs a private reporting channel first.
