# warpcode

A local CLI daemon that acts as an HTTP forward proxy for [OpenCode](https://opencode.ai/), routing its outbound traffic through Cloudflare WARP and rotating the egress IP when the free-tier quota is exhausted.

> Project status: early development (M0–M1 complete, M2 in progress).

## Documentation

- [ARCHITECTURE.md](ARCHITECTURE.md) — component boundaries, interfaces, and configuration reference.
- [PLAN.md](PLAN.md) — milestones and task breakdown.

## Development

Requires Go 1.26+ (required by `warp-pool`).

```sh
make build   # build bin/warpcode
make test    # run tests with -race
make lint    # run golangci-lint
```

## License

[MIT](LICENSE)
