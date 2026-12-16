# Security

## Threat model

Mill's model today is containment, not an adversary, until it has more than one tenant ([ADR-018](docs/adrs/018-a-runs-sandbox-is-a-systemd-nspawn-machine.md)). The machine backend keeps a session that goes wrong (a mistake, a bad instruction, something it read and believed) away from the host and from mill's credentials.

It isn't built to run untrusted repositories or work on any backend. The local backend doesn't isolate sessions from mill at all.

## Reporting

Open an issue. Mill is small and early, so there's no private reporting process. Say who can do what, what they need first, how you showed it, and whether it breaks containment as described above. Don't paste real credentials.
