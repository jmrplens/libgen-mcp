# Active mirror health probe and health-based ranking

Date: 2026-12-26

Mirror failover is reactive only: `internal/mirrors` returns a statically ordered
list and `internal/libgen` puts a failed mirror in a 45-second cooldown. When
every mirror is dead, a page request pays `LIBGEN_MCP_TIMEOUT` per mirror per
retry pass. With the defaults (8 candidates, 10 s timeout, 3 passes) that is
about four minutes before open-access results are returned; when the preferred
mirror is down but another works, every call tries the dead preferred one again
once its cooldown expires.

A liveness check that only fetches a homepage is not enough. Measured from one
host on 2026-12-26, several LibGen domains answered 200 for `/` while stalling
with no bytes for more than 12 s on `/index.php?req=<term>`, the endpoint
`search` actually calls. A third-party status monitor that checks homepages
from its own network would have marked those mirrors healthy.

## Decision

- Probe each candidate from the deployment's own network with the search
  request the tool uses (`/index.php?req=<fixed term>`) and the existing parser,
  then check `/ads.php` with an md5 returned by the probe search so the
  download route is covered too. A mirror is healthy only when both checks
  pass.
- Run the probe in the background every `LIBGEN_MCP_MIRROR_PROBE_INTERVAL`
  (default `10m`, `0` disables), with one prompt pass at startup and then one
  mirror per stagger step (`interval / candidates`), through the shared rate
  limiter. The probe budget reuses `LIBGEN_MCP_TIMEOUT`.
- Rank candidates healthy first, unknown next, unhealthy last, preserving the
  configured order within each group. Real request outcomes update the same
  table (a success or permanent 4xx is reachable, a transient failure is not).
- When every candidate is known unhealthy, a page request tries one candidate
  once and returns `ErrAllMirrorsFailed`, rather than sweeping the list on every
  retry pass.
- Publish healthy/unhealthy/capacity counts as `libgen_mcp.mirrors.*` gauges and
  add `cmd/probe --all` for an operator-facing one-shot table.

## Consequences

- A mirror that answers the homepage but not search or downloads is no longer
  trusted.
- An all-dead list costs one timeout instead of one timeout per mirror per pass;
  a mirror that recovers between probes is picked up by the next probe cycle or
  the next successful request.
- The probe adds two or three requests per mirror per interval (for the default
  10 minutes and 8 mirrors, roughly one request every 40 s on average) and the
  server makes those requests even when no caller is searching.
- Unit tests that build a `Config` literal get a zero interval and therefore no
  background loop; `config.Load` sets the 10-minute default.
