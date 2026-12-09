# Mill

Mill is the [Steading](https://stead.ing/) component that works the stream of tasks in [skift](https://github.com/steading-ai/skift): the piece of the software factory that consumes skift tickets and delivers running software. Scoped the way skift was scoped: *just* a workflow runner — it claims a ready node, selects a workflow, drives gated steps with evidence, and reports a result with provenance. It does not plan, hold a backlog, or converse.

Design first, code second. Read [docs/prd.md](docs/prd.md), then [docs/domain-model.md](docs/domain-model.md), [docs/architecture.md](docs/architecture.md), and [docs/ledger.md](docs/ledger.md). [docs/core-principles.md](docs/core-principles.md) are the decision filters. [docs/roadmap.md](docs/roadmap.md) is where this is going. Where mill sits in the suite is on [its page in Steading's wiki](https://github.com/steading-ai/wiki/blob/main/pages/mill.md).

## Status

Early, and in use: mill delivers work on its own repository, inside the sandbox [docs/sandbox.md](docs/sandbox.md) describes. The `quick-fix` and `feature` workflows ship with it. [docs/roadmap.md](docs/roadmap.md) says what each milestone makes possible.

Mill also does work that belongs to other Steading components, which don't exist yet: it provisions each run's sandbox, which belongs in [croft](https://github.com/steading-ai/wiki/blob/main/pages/croft.md), and brokers the model credential through its credential gateway, which belongs in [the gateway](https://github.com/steading-ai/wiki/blob/main/pages/gateway.md).

The repository's work is held in skift (project `mill`) and worked one node at a time. The reference harness that built the first milestones is in `harness/`: see [harness/README.md](harness/README.md) and `/ralph-loop`.

```
harness/.venv/bin/python harness/loop.py --epic '#1' --dry-run   # what is ready under the milestone
harness/.venv/bin/python harness/loop.py --epic '#1'             # run until it drains
```

`mise install` creates the venv; `SKIFT_PROJECT=mill` is set by `mise.toml`.

## Contributing

Mill is built in the open in the [steading-ai](https://github.com/steading-ai) organization. Join the discussion on [Discord](https://discord.gg/BjCu2vHgX4), and start with an issue or a Discord thread before spending tokens on a contribution. [Contributing](https://github.com/steading-ai/wiki/blob/main/pages/contributing.md) says where the work is and how to send it, including [how to report a vulnerability](https://github.com/steading-ai/wiki/blob/main/pages/contributing.md#security), and [governance](https://github.com/steading-ai/wiki/blob/main/pages/governance.md) says how decisions are made and who merges.

## License

Mill is released under the [ISC license](LICENSE.md).
