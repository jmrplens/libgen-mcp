# Architecture

**Explanation** — for anyone asking why the server is built the way it is.

`libgen-mcp` federates a set of bibliographic catalogs and open-access providers behind four
MCP tools. Underneath, it is a thin server around an HTTP client for the primary catalog's
`libgen.li` mirror family, plus a set of pluggable download sources. This page describes the
three pieces that do the work: the resilient **HTTP client** (mirror discovery, failover,
retry, cooldown), the **download pipeline** (resolve → stream → resume → verify → atomic
rename), and the **multi-source chain**.

## HTTP client

Page-level requests (`search`, `get_details`, and the LibGen link resolution used by
downloads) go through a single client that makes the mirror family look like one reliable
endpoint.

### Outbound address policy

Almost every URL this server fetches was chosen by someone else: a publisher's full-text link
deposited with Crossref, a repository's download URL republished by Unpaywall, OpenAlex or
CORE, a `citation_pdf_url` scraped off a publisher page. Nothing in that pipeline stops one of
those URLs from naming the loopback interface, the operator's LAN, or a cloud
instance-metadata endpoint — and if it did, the server would be acting as a proxy into a
network the depositor could never reach directly. That is server-side request forgery, and
`internal/netguard` is where it is refused.

The check lives in the dialer's `ControlContext` hook rather than on the URL, because only the
dialer sees what the name actually resolved to. A URL-level check is defeated by a public
hostname with a private `A` record and by DNS rebinding; the hook is handed the concrete IP
microseconds before `connect`. Blocked: loopback, `0.0.0.0/8`, the IPv4 broadcast address,
link-local unicast and multicast (`169.254.0.0/16`, which contains `169.254.169.254`, and
`fe80::/10`), every multicast scope, RFC 1918 and RFC 4193 private space, and RFC 6598
carrier-grade NAT — each also in its IPv4-mapped IPv6 disguise.

Because the policy is installed on the shared `Transport`, every download source, every
liveness probe, every discovery provider and every mirror lookup inherits it at once, rather
than each having to remember. A complementary redirect policy bounds the chain at five hops
and strips `Authorization`, `Cookie` and `Referer` whenever a redirect changes scheme, host or
port — which is the one protection the dialer cannot give, since `net/http` keeps those
headers for any _subdomain_ of the original.

**A host the operator named is exempt from the private-address tier, whatever it resolves
to.** The hosts of `LIBGEN_MIRROR` and `LIBGEN_MCP_SCIHUB_HOSTS`, plus each mirror family's
own catalog, preferred mirror and fallback list, are the destinations this deployment chose
for itself; everything else — a resolved download URL, a provider's result, a mirror hostname
scraped from the catalog page, a redirect hop that leaves a named host — is somebody else's
and gets the strict tier. The distinction cannot be a property of the client, because the same
client fetches both, so it is stamped per request and read in the dialer. See
[the operator-named-host ADR](decisions/2026-09-17-an-operator-named-host-is-exempt-from-the-destination-guard.md)
for the reasoning and the costs.

`LIBGEN_MCP_ALLOW_PRIVATE_ADDRESSES=true` lifts the tier for every destination at once, in
both directions. It is off by default, and since the exemption above covers the case it
existed for — an operator running their own mirror on their own network — a deployment that
set it only for that can now drop it.

It does **not** lift everything. Four addresses are refused whatever the flag says — the cloud
instance metadata endpoints (`169.254.169.254`, `169.254.170.2`, `fd00:ec2::254` and
`100.100.100.200`) — in the dialer and on every redirect hop alike. The hatch exists so this
server can reach a machine you own; nothing in that intent covers letting a URL someone
deposited in an open-access index fetch the cloud credentials of the machine the server runs
on and hand them back as a file. The four are named individually rather than derived from the
ranges around them, because a rule that holds even for a deployment which has deliberately
opened its own network must be as narrow as it can be.

**Behind `HTTP_PROXY` or `HTTPS_PROXY` the dialer sees only the proxy**, so the guard splits
its two questions. The dial to the proxy is the operator's own configuration and answers to
the metadata tier alone: a corporate proxy on `10.x` is not refused for its own address, as it
was before, when it was judged under the destination's rule and every host the operator had
not named — Crossref, arXiv, Unpaywall, every download URL — failed on the proxy's address.
The destination behind the proxy is judged per request, before anything is sent, under both
tiers, as far as its URL spells it: an address gets exactly the rule the dialer would have
applied to it, so `http://169.254.169.254/` or a private address nobody named is refused behind
a proxy as it is without one. "An address" means every spelling a C resolver reads as one
through `inet_aton` — `2852039166`, `0xa9fea9fe`, `0251.0376.0251.0376` and `169.254.43518`
are all `169.254.169.254` to it — and a host whose last label only looks numeric is refused
outright; the redirect check reads hosts the same way. A hostname is resolved by the proxy, so
the private-address tier behind it is the proxy's decision, but the metadata tier is not: the
name is also resolved here, under a two-second bound, and refused if any address it answers
with is a metadata endpoint. A lookup that fails does not refuse, because a machine behind a
proxy often cannot resolve what its proxy can, and refusing on silence would break every such
deployment. Per request rather than per dial because
`net/http` keys a plain-HTTP connection through a proxy on the proxy alone, so one pooled
connection carries requests to many destinations. The proxy is recognized by comparing the
address the dialer is asked for with the one `net/http` will dial for the request's proxy, as
strings; a spelling the two disagree about falls back to judging the proxy as the destination,
which can refuse more, never permit more.

### Mirror discovery

Candidate mirrors are supplied by a `Manager`:

- The live list is fetched from the
  [shadowlibraries](https://shadowlibraries.github.io/DirectDownloads/libgen/) directory and
  cached for **24 hours** in the OS cache directory
  (`~/.cache/libgen-mcp/mirrors.json` on Linux, `~/Library/Caches/libgen-mcp/mirrors.json`
  on macOS).
- On startup the manager prefers, in order: a valid disk cache, a live fetch (which it then
  writes to cache), a stale cache, and finally a hardcoded fallback list. Only the fallback
  is not memoized, so the next request retries discovery instead of pinning to it.
- The preferred mirror (`libgen.li` by default, or `LIBGEN_MIRROR` when set) is always
  placed first. Setting `LIBGEN_MIRROR` moves that host to the front; discovery still runs and the rest of the
  list stays available for failover.
- A long-running server re-discovers once the in-memory list exceeds its 24-hour TTL, so it
  picks up mirror changes without a restart.

### Mirror health probe

A candidate's position in the list follows its measured liveness as well as its discovery
order:

- The background probe (enabled by default, `LIBGEN_MCP_MIRROR_PROBE_INTERVAL`, default
  `10m`) asks each mirror's `/index.php` with a fixed search term and parses the answer with
  the same parser `search` uses; it then checks `/ads.php` with an md5 from the returned page
  so the download route is covered too. A timeout, 5xx/429, browser challenge or unparseable
  layout marks the mirror unhealthy; a mirror that answers search but not the download route
  is unhealthy as well. The probe budget is `LIBGEN_MCP_TIMEOUT` and every probe request goes
  through the shared rate limiter.
- One prompt pass runs at startup, then one mirror is refreshed per stagger step
  (`interval / candidate count`), so steady-state traffic is spread across the interval
  instead of arriving in a burst.
- Candidates are ranked **healthy first, unknown next, unhealthy last**, preserving the
  configured order within each group. `LIBGEN_MIRROR` therefore stays first among healthy
  mirrors, and a live mirror is preferred over a dead preferred one.
- Real requests feed the same health table: a success or a permanent 4xx (the host answered)
  marks the mirror healthy; a transient failure marks it unhealthy; the next probe restores
  it when it recovers.
- When every candidate is known unhealthy, a page request tries one attempt against the most
  promising candidate (most recent success, else the first) and returns `ErrAllMirrorsFailed`
  if it fails, instead of sweeping the full list on every retry pass.

### Failover, retry, and cooldown

For each page request the client sweeps the candidate mirrors in health-ranked order
(healthy, then unknown, then unhealthy; configured order within each group) and classifies
every failure:

- **Transient** (network error, timeout, HTTP 5xx, or 429): the mirror is put in a
  **45-second cooldown** and the request is retried on the next pass, up to
  `LIBGEN_MCP_RETRY_ATTEMPTS` passes, with a growing backoff (base 200 ms, doubling per
  attempt, capped at 30 s, plus jitter).
- **Permanent** (a 4xx other than 429, e.g. 404/403): the mirror is removed from the
  remaining passes and the request fails over to the next candidate immediately — no
  cooldown, no backoff.

When a mirror is in cooldown it is skipped; if every eligible mirror is cooling down, the
full list is tried anyway (better than nothing). The outcome is distinguished so the caller
can react correctly:

- `ErrAllMirrorsFailed` — at least one transient failure occurred: a genuine connectivity
  problem.
- `ErrRequestRejected` — every mirror returned a permanent error: a normal "not found /
  rejected", not a network alarm.

All outbound requests (page requests and file streams alike) pass through a shared
token-bucket rate limiter sized by `LIBGEN_MCP_RATE_RPS` and `LIBGEN_MCP_RATE_BURST`.

## Download pipeline

Downloads use a separate HTTP client with **no global timeout** — long transfers are bounded
by the request context and a progress-aware stall guard, not a fixed deadline. Concurrency is
capped by a semaphore of size `LIBGEN_MCP_MAX_CONCURRENT_DOWNLOADS`; extra downloads queue for
a slot (and can be canceled while queued, before touching the network).

### Start-retries and the stall guard

Two mechanisms make downloads resilient without ever cutting a healthy transfer:

- **Staged start-retries.** Getting a download to _begin_ — resolving a fresh URL, connecting,
  and pulling the first byte — is retried on a schedule (`LIBGEN_MCP_DOWNLOAD_START_RETRY_WAITS`,
  default `5s,5s,5s,10s,10s,10s,15s`: 8 attempts over ~60 s). A resolve error, connection error,
  a host that never answers, a non-2xx status, or a 2xx response that yields no bytes is
  retried; each retry resolves afresh
  so an expired key is renewed. The moment bytes flow, start-retries stop and streaming begins.
  This wraps a _single_ source attempt — the multi-source chain still advances to the next
  source when one is exhausted. When every source fails to start, the download returns an
  actionable error (`errDownloadCouldNotStart`) guiding the caller to retry now, retry later, or
  ask the user.
- **Progress-resetting stall timeout.** A download is aborted only when **no** bytes arrive
  within `LIBGEN_MCP_DOWNLOAD_STALL_TIMEOUT` (default 60 s). Every received byte resets the
  window, so a slow-but-progressing transfer (20–50 kB/s is common) is never cut, while a truly
  dead connection is dropped after the window with its `.part` kept for resume. The window also
  covers the wait for the response, and each redirect hop gets a whole one: a host that takes
  the request and never answers is a failed start, handled by the start-retries above and then
  by the next source. It is implemented as a guard that cancels the request's context on
  silence — the per-request `LIBGEN_MCP_TIMEOUT` is never applied to a stream. Caller (LLM)
  cancellation aborts promptly.

For a given item the pipeline:

1. **Resolves** the item against a source to a concrete, streamable URL (plus any headers,
   a verify-MD5 flag, and a fallback extension).
2. Computes a deterministic **partial (`.part`) path**, namespaced by source name and a key
   (the MD5 for books, or a hash of the DOI/URL otherwise), and takes a per-partial lock so
   two downloads of the same target never corrupt each other.
3. **Fetches** the file under the start-retry schedule (re-resolving on each attempt); if bytes
   are already on disk it sends a `Range` header to **resume** from that offset.
4. Inspects the response: a `206` whose `Content-Range` start matches the existing bytes
   resumes; a `200` restarts from zero; anything else is a failure.
5. **Validates** the response — rejects HTML error pages (by `Content-Type` and by sniffing
   the first 512 bytes), enforces the size cap against the full expected size, and checks
   free disk space.
6. **Streams** the body into the `.part` file while computing its MD5 and reporting throttled
   progress, under the progress-resetting stall guard. On resume it re-hashes the bytes already
   on disk so the final digest covers the whole file.
7. **Verifies** (for MD5-keyed sources) the digest against the requested MD5. A mismatch or
   an oversized transfer deletes the partial; a transient short read keeps it so a later call
   can resume.
8. **Atomically renames** the completed `.part` to the final destination, then **sweeps** the
   partials the failed legs of this call left behind: a partial is only worth keeping while the
   item is still unresolved, and once a source delivers the file the rest are litter in the
   caller's download directory. Each removal takes that path's lock and skips the partial when
   another download holds it, so a concurrent transfer is never unlinked from under.

An explicit `filename` always wins. With none, the name turns on whether the bytes were
digest-verified: a **verified** (`md5`) download is named `Author - Title (Year).ext` from the
record, while an **unverified** (`doi`/`isbn`) one keeps the announced `Content-Disposition`
name stripped of mirror marks and falls back to the requested identifier — naming an unverified
delivery after the record that was asked for would dress a wrong file in the right name. Every
name is sanitized, with a source-provided extension appended when it has none. See
[Tools](tools.md#how-the-saved-file-is-named) for the full rule.

### Download flow

```mermaid
flowchart TD
    A[download: md5 and/or doi] --> B[Build source chain<br/>filtered by Supports]
    B --> B2[Skip sources in cooldown<br/>unless every one of them is]
    B2 --> C{Next source?}
    C -- none left --> Z[Return joined errors]
    C -- yes --> D[Resolve item to file URL]
    D -- not indexed --> C
    D -- unavailable --> Y[Cool the source down<br/>for 5 minutes]
    Y --> C
    D -- resolved --> E[Acquire concurrency slot<br/>+ per-partial lock]
    E --> F{Partial .part exists?}
    F -- yes --> G[Fetch with Range header]
    F -- no --> H[Fetch from start]
    G --> I{206 range matches?}
    I -- yes --> J[Resume: append]
    I -- no / 200 --> K[Restart from zero]
    H --> K
    J --> L[Validate: reject HTML,<br/>size cap, disk space]
    K --> L
    L -- rejected --> C
    L -- ok --> M[Stream to .part<br/>compute MD5 + progress]
    M -- short read --> N[Keep .part for resume] --> C
    M --> O{Verify MD5?}
    O -- book: mismatch --> P[Delete .part] --> C
    O -- ok / not required --> Q[Atomic rename to destination]
    Q --> S[Sweep the failed legs' .part files<br/>skipping any another download holds]
    S --> R[Clear the source's cooldown, then return<br/>DownloadResult: path, size, name_origin, verified, resumed]
```

The destination name is chosen by the verified/unverified rule above — which on an
**unverified** download does use the announced `Content-Disposition` name, stripped of mirror
marks, and never does on a verified one — and the result reports which of the four origins it
came from in `name_origin`. The result reports **no** source and **no** mirror: both remain
server-side, on the `source resolved` log line, because
a tool result may reveal only what the call already revealed. A `resolve_only` call is the one
exception the rule allows — it returns a direct URL instead of a saved file, and that URL's own
host names the provider, so `resolved.source` travels beside it. See
[Tools](tools.md#what-the-result-withholds) and
[the result-disclosure ADR](decisions/2026-08-08-result-reveals-only-what-the-call-revealed.md).

## Multi-source chain

Download sources implement a common interface — `Name`, `Supports(item)`, and
`Resolve(ctx, item)` — so the shared pipeline stays provider-agnostic. The chain is built
from configuration in the fixed order `unpaywall → openalex → europepmc → biorxiv → rfc → nist → dagstuhl → acl → zenodo → scielo → fao → fatcat → core → crossref → oapen → archive → scihub → scidb → libgen → randombook → annas`, and each
source is offered only the items it supports:

| Source       | Keyed by                       | Role                    | In one line                                                                                             |
| ------------ | ------------------------------ | ----------------------- | ------------------------------------------------------------------------------------------------------- |
| `unpaywall`  | DOI                            | Open-access articles    | The best open-access PDF link the Unpaywall API knows for a DOI.                                        |
| `openalex`   | DOI                            | Open-access articles    | The same open-access index as Unpaywall, keyless by default, with an optional key.                      |
| `europepmc`  | DOI                            | Open-access articles    | A PMC open-access PDF, gated by Europe PMC and taken from NCBI's PMC Article Datasets.                  |
| `biorxiv`    | `10.1101` DOI                  | Open-access preprints   | The latest version's `.full.pdf` on bioRxiv or medRxiv.                                                 |
| `rfc`        | `10.17487` DOI                 | Internet standards      | The RFC Editor's canonical `.txt`, built from the RFC number.                                           |
| `nist`       | `10.6028` DOI                  | NIST standards          | The DOI resolver's redirect, which ends at the PDF on `nvlpubs.nist.gov`.                               |
| `dagstuhl`   | `10.4230` DOI                  | Open-access proceedings | LIPIcs, OASIcs, DARTS and the Dagstuhl Reports, off the DROPS document page.                            |
| `acl`        | `10.18653/v1`/`10.3115/v1` DOI | Open-access proceedings | `aclanthology.org/<id>.pdf`, built from the identifier the DOI embeds.                                  |
| `zenodo`     | `10.5281/zenodo` DOI           | Open-access deposits    | The best file in the record, listed through the one `/api` path robots.txt allows.                      |
| `scielo`     | `10.1590` DOI                  | Open-access articles    | SciELO Brazil's own PDF, off the article page the DOI resolves to.                                      |
| `fao`        | `10.4060` DOI                  | UN agency documents     | The FAO Knowledge Repository item's bitstream, reached through the one REST endpoint robots.txt allows. |
| `fatcat`     | DOI                            | Preserved full text     | Internet Archive Scholar's preserved copies, each probed before use.                                    |
| `core`       | DOI                            | Open-access articles    | CORE's download URL, returned only when it still serves a live copy.                                    |
| `crossref`   | DOI                            | Publisher-deposited     | The full-text link the publisher deposited with Crossref, probed before use.                            |
| `oapen`      | DOI/ISBN                       | Open-access books       | An openly licensed monograph, after OAPEN's record confirms the identifier.                             |
| `archive`    | ISBN                           | Public-domain books     | An Internet Archive scan, only when public and not lending-restricted.                                  |
| `scihub`     | DOI                            | Article fallback        | The PDF embedded by the first Sci-Hub mirror that serves an article page.                               |
| `scidb`      | DOI                            | Article fallback        | The PDF embedded in Anna's Archive's SciDB viewer.                                                      |
| `libgen`     | MD5                            | Primary book provider   | The LibGen link chain (`ads.php` → `get.php` → CDN), with MD5 verification.                             |
| `randombook` | MD5                            | Book fallback           | Fresh libgen-family mirrors discovered through the randombook.org API.                                  |
| `annas`      | MD5                            | Book fallback           | Anna's Archive over public IPFS gateways, or the member API when a key is set.                          |

Two of these are off by default: `unpaywall` needs `LIBGEN_MCP_UNPAYWALL_EMAIL` and `core`
needs `LIBGEN_MCP_CORE_KEY`, and without those an unconfigured deployment does not have them
in the chain at all. For what each source reaches, how it resolves an identifier, the traps
measured against it and the crawl rules it observes, see [Download sources](sources.md) — this
table is only the index.

Because the chain is a single ordered slice filtered by `Supports`, an md5-keyed book item is
offered `[libgen, randombook, annas]`, an ISBN-keyed one `[oapen, archive]`, an article item
`[unpaywall, openalex, europepmc, biorxiv, rfc, nist, dagstuhl, acl, zenodo, scielo, fao, fatcat, core, crossref, oapen, scihub,
scidb]`, and an item carrying both
an md5 and a DOI is offered article sources first, then book sources. `LIBGEN_MCP_SOURCES` removes sources from
this chain without reordering it. `Download` tries each supporting source in turn and returns
the first success; if all fail, it returns the joined per-source errors.

### Per-source cooldown

A source that fails because it is **unavailable** — a transport error, a timeout, a 5xx or a
429 — is set aside for 5 minutes, so the next download does not spend its resolve budget
(`LIBGEN_MCP_RESOLVE_BUDGET`, default 30 s per source) on a
provider that just proved unreachable. This is the source-level counterpart of the per-mirror
cooldown in the HTTP client, and it matters most for a service that is down for hours at a
time: without it, every article download pays the full per-source budget for that provider
again and again.

A source that answers correctly that it does **not hold the item** — not indexed, not open
access, no preserved copy — is never set aside: that is a normal, correct answer about one
item and says nothing about the provider's health. The two cases are told apart by the error
taxonomy each source tags its failures with (`ErrSourceUnavailable` vs `ErrNotIndexed`).

A third tag, `ErrSourceRefused`, covers a refusal that asking again cannot change: an anti-bot
interstitial in front of a page, or a member API rejecting the account key. Like a clean miss it
skips the start-retry schedule, because the refusal is still standing after every wait the
schedule would spend. Unlike unavailability it never sets the source aside, because a refusal on
one route says nothing about the source's others: Anna's member API keeps answering while its
HTML pages are challenged.

Two rules bound the behavior:

- A cooldown only deprioritizes. When **every** source able to serve an item is in cooldown,
  the chain tries them all anyway — better to try than nothing — and says so in the log. An
  explicit `source:` argument therefore always reaches the source it names.
- A success lifts it. A source that just served a file is not unavailable, so serving one
  clears its cooldown.
- Nothing is persisted. The state lives on the client for the life of the process, so a
  restart starts clean.

Both decisions are visible in the log alongside the existing per-source attempt lines: a
skipped source is reported at `INFO` with the instant its cooldown expires, and an
all-cooled-down bypass at `WARN`.

## Search path

The download chain above is one of two federations in the server. The other is the search
path, which is structured differently: the download chain is ordered and stops at the first
success, while the searchers run concurrently and their answers are merged.

A search always queries the Library Genesis catalog through the same failover client. Whether
it also queries the **extra searchers** — Anna's Archive plus the open-access providers
(arXiv, OpenAlex, Europe PMC, Crossref, OpenLibrary, Project Gutenberg), the bibliographic
indexes (dblp, PubMed) and ERIC — is decided by `ExtraSourcesMode`, resolved per call from the `extra_sources` argument and falling
back to `LIBGEN_MCP_EXTRA_SOURCES`:

| Mode     | When the extras run                            | Scheduling                                                              |
| -------- | ---------------------------------------------- | ----------------------------------------------------------------------- |
| `auto`   | Only when the catalog returns nothing or fails | After the catalog, since the decision depends on the catalog's answer   |
| `always` | Every search                                   | Concurrently with the catalog, since the decision does not depend on it |
| `never`  | Never                                          | —                                                                       |

Each extra searcher implements `discovery.Provider` (`Name`, `Search`), and `Federate` runs
the set concurrently with per-provider panic recovery, so one failing provider cannot fail the
search. The merge is keyed by identifier space: Anna's hits carry an md5 and join `results`
labeled `origin: "annas"`, while the open-access hits carry a DOI and stay in `open_access`.
Duplicates are dropped by md5, and a file present in both the catalog and Anna's keeps the
catalog record, which carries the richer metadata. Among the extra searchers a hit is also
dropped when its DOI, or failing that its title and year, was already seen, keeping the first
in provider order. That makes the order a decision: arXiv leads because its PDF is always its
own file, and OpenAlex and Europe PMC come before Crossref because their open-access flag says
what a reader can fetch, where Crossref's is a licence.

Three pieces of state outlive the search that created them, because a fresh set of providers
is built for every search and anything kept on a provider value would be forgotten by the
next one:

- **Pacing.** Each provider's search requests wait on one bucket per upstream for the whole
  process (`internal/discovery/pace.go`), so concurrent searches share an upstream's rate
  rather than each bringing a full bucket. A token due more than a second away is handed back
  unspent and that provider sits the search out, because `Federate` answers only when every
  provider has. Anna's Archive is the one searcher left unpaced: its refusal window is what
  keeps it polite.
- **Refusal windows.** A provider that meets a bot check or a refusal (dblp, Anna's Archive)
  is left alone for fifteen minutes, logged once (`internal/discovery/refusals.go`).
- **The OpenAlex credit budget.** `internal/openalex` holds one budget for the process,
  shared by the `openalex` search provider, the `openalex` download source and `get_details`'
  related works, because OpenAlex meters every caller by address.

A `year_from`/`year_to` range is pushed into the query of every provider whose API takes one
(`discovery.RangeSearcher`), and every provider's results are filtered to the range after they
arrive. The catalog has no range filter, so its page is filtered after it is fetched.

ERIC is a searcher with no matching download source, and deliberately so. Its contribution is
education grey literature — reports, dissertations, agency documents — which carries no DOI,
so it fits neither key space the download chain understands. It needs neither: ERIC serves
every full text it holds from a URL derived from the record's accession number, so a hit
arrives with its `pdf_url` already filled in and there is nothing for a `Resolve` to resolve.
Adding an ERIC identifier to `Item`, `download` and `read` would have widened three schemas to
wrap a string concatenation. See
[the source-and-capability-scope ADR](decisions/2026-07-22-source-and-capability-scope.md).

`get_details` follows the same split. An md5 the catalog has no record for — which is what an
escalated search returns — falls back to Anna's own record page, parsed by label rather than
by position because the field set varies by source collection. A DOI that neither the catalog
nor Crossref knows falls back to the CSL-JSON record its own registration agency (DataCite,
mEDRA and the rest) serves through `doi.org` content negotiation, labeled
`file.origin: doi.org`.

Three optional parts of `get_details` reach beyond the record:

- **`citation`** sends a pasted reference to Crossref's bibliographic search and continues as
  a lookup by DOI only when the best candidate clears both a score margin over the runner-up
  and a title-coverage check. Otherwise the candidates come back and nothing is chosen.
- **`cite_as`** asks `doi.org` for each requested style, concurrently under one 8-second
  ceiling, when the record's DOI is one that names this work. Any other record, or a style the
  registry did not answer, is built locally from the record's own fields, and each style says
  which path produced it.
- **`related`** lists references or citing works from OpenAlex: a free single-entity lookup by
  DOI, then one filtered query costing one credit of the shared budget.

All three are outbound metadata, so `LIBGEN_MCP_ENRICH=false` governs them with the rest: a
`citation` is refused, `related` is not looked up, and every `cite_as` style is built locally.

For the conceptual walk-through with diagrams, see [How search works](how-search-works.md).

## Transports

The server speaks MCP over one of two transports, selected at startup:

- **stdio (default).** With no `--http` flag the server runs over stdio, reading requests on
  stdin and writing responses on stdout (logs go to stderr). This is the mode MCP clients
  such as Claude Code, Claude Desktop, Cursor, and VS Code use: the client launches the
  binary as a child process and speaks to it locally, one client per process. Started from a
  terminal it prints a few lines to stderr saying so and then serves anyway — a terminal on
  stdin is a legitimate way to hand-drive the protocol, and the message exists because the
  alternative is a process that appears to do nothing.
- **streamable HTTP (opt-in).** Started with `--http` — either a TCP address (for example
  `libgen-mcp --http :8080`) or the path of a unix socket (`libgen-mcp --http
  /run/mcp-libgen.sock`) — the server instead serves the streamable HTTP transport,
  suitable for running centrally and connecting remote HTTP-capable clients. In this mode it
  also mounts a `GET /health` readiness endpoint that returns `200` and a JSON body carrying
  `status`, `version`, `commit`, `build`, `config_digest`, `started_at` and `uptime_seconds`
  while the server is serving — handy for container and load-balancer health checks. It
  also publishes two server cards — the SEP-2127 discovery card at `GET /server-card`
  and, for the scanners that already fetch it, the enumerating one at the legacy
  `GET /.well-known/mcp/server-card.json` — both served with
  `Access-Control-Allow-Origin: *` so a directory or scanner — a browser-based
  one included — can read them without opening an MCP session. Those routes
  and the MCP endpoint are the whole HTTP surface: every other path answers `404`.

Both transports share the same download pipeline and HTTP client; the surface they present
differs in one place, below. Termination signals (SIGINT/SIGTERM) drain in-flight work
and shut the active transport down gracefully. Because a `--http` server answers clients whose
disk it cannot write to, it flips `download` into remote download mode: every call returns a
link (a `resource_link` plus a `resolved` object) instead of saving a file. A unix socket is
still a non-empty `--http` value, so it is in remote mode too — which is right, since a socket
behind a reverse proxy serves clients that are not on this machine, but it does surprise people
who read "unix socket" as "local". See
[Tools](tools.md#where-the-file-goes-local-vs-remote) for details.

A remote deployment also does not **fetch** files, which is a different claim from not saving
them: `LIBGEN_MCP_SERVER_FETCH` defaults to off there, and with it off the `read` tool is not
registered at all, because returning one page of text means pulling the whole file over an
egress IP shared by every user of the deployment. The rule is drawn at the file body: link
resolution, `search` and `get_details` still reach the mirrors, since those are small requests
and moving them client-side would leave the server with nothing to do. An operator lifts it
with `LIBGEN_MCP_SERVER_FETCH=1`. See
[Configuration](configuration.md#libgen_mcp_server_fetch) and
[Tools](tools.md#read-is-not-on-every-deployment).

### Which transport, and who decides

The rule above — no `--http` means stdio — is still true and still the default, but it is no
longer the whole rule. `--transport` states the choice outright, and takes `stdio`, `http` or
`auto`:

- `--transport stdio` serves stdio whatever else was given. A `--http` value alongside it is
  warned about rather than ignored, because an address that quietly does nothing is the
  hardest kind of misconfiguration to notice.
- `--transport http` serves HTTP. `--http` supplies the address; without one it binds
  `:8080`, which is a listener anything on the network can reach — so
  `LIBGEN_MCP_ALLOW_PRIVATE_ADDRESSES` is refused there, exactly as it is for `--http :8080`
  typed out.
- `--transport auto` **reads the answer off standard input**, which is what lets one container
  image serve a published port and still work with `docker run -i`.

The inference asks "did anybody hand this process a stdin at all", not "is this a terminal" —
a terminal and `/dev/null` are both character devices, so the second question cannot separate
a person from a container started without `-i`. Only `/dev/null` means HTTP; a pipe (an MCP
client), a terminal (a person), a regular file (a replayed session) and a socket (a
supervisor) all mean stdio. An unrecognized shape means stdio too, because that error is
visible in seconds while the other one is a client hanging with no output at all. Whatever it
decides, it logs the observation it decided on. When it chooses stdio, an address `--http`
supplied is noted at `INFO` rather than warned about: under `auto` the address answers the HTTP
case stdin did not pick, and the image's own command gives one. A stated `--transport stdio`
that drops an address is still a `WARN`.

Everything downstream reads the **resolved** answer rather than the flag: the socket mode, the
listener, whether `download` returns links instead of files, whether the server may fetch file
bodies at all, and the private-address refusal.

### Where the server listens

`--http` takes either a TCP address or the path of a unix socket, and one rule decides which:
**a value containing a path separator is a filesystem path; anything else is a TCP address.**
So `--http /run/mcp-libgen.sock` and `--http ./mcp.sock` bind a socket, while `--http :8080`,
`--http 127.0.0.1:8080` and — deliberately — `--http mcp.sock` bind TCP. That last one is not
an oversight: a bare name is indistinguishable from a hostname, and guessing wrong would
silently bind something other than what was asked for. Give a socket a path, even a relative
one.

Which of the two to pick, what the socket's mode means, what happens to a file already at that
path, and how TLS is terminated and renewed are deployment decisions rather than transport
mechanics, so they live on one page of their own:
**[HTTP server mode → Where the server listens](http-server-mode.md#where-the-server-listens)**.

The startup line names what was actually bound — `listening on unix socket
/run/mcp-libgen.sock (http)`, or `listening on https://127.0.0.1:8443` — because the listener's
own address is misleading in both of these modes. A unix listener reports a bare path with
nothing marking it as a socket, and a TLS listener reports the address of the plain listener it
wraps, so an https endpoint would otherwise print as an unadorned `host:port`.

Proxy configurations for both listener kinds are in
[Behind a reverse proxy](deploy/reverse-proxy.md), and the Compose files in
[Containers and orchestration](deploy/containers.md).

### Stateless mode

The HTTP transport is **stateless by default**
([SEP-2567](https://github.com/modelcontextprotocol/modelcontextprotocol/pull/2567)): the
server neither reads nor sets `Mcp-Session-Id`, every POST is a self-contained request served
by a temporary session, and `GET`/`DELETE` on the MCP endpoint answer
`405 Method Not Allowed` with `Allow: POST`. That answer belongs to the endpoint and to
nothing else: `GET /health` is a separate route and is unaffected, and a path this server does
not serve answers `404` rather than `405` (see below). Stateless is what MCP protocol
`2026-07-28` requires over HTTP; the session-based transport negotiates `2025-11-25` or
older.

It suits this server: there is no authentication and no per-client state, so a single shared
MCP server answers every request and a session bought nothing. Sessionless also means any
number of replicas can sit behind a plain round-robin load balancer with no sticky routing.

**Every flag below also has a variable**, named `LIBGEN_MCP_` plus the flag in upper case with
dashes as underscores — `--http-path` is `LIBGEN_MCP_HTTP_PATH`, `--rate-limit-rps` is
`LIBGEN_MCP_RATE_LIMIT_RPS`. The one exception to the spelling is `--http` itself, whose
variable is `LIBGEN_MCP_HTTP_ADDR`, because `LIBGEN_MCP_HTTP` would read as a switch rather
than an address. The precedence is this server's usual one: **an explicitly passed flag, then
the environment, then the default** — so a compose file's `environment:` block can configure a
deployment whose image sets no `command:`, and a single `command:` override still wins for the
one setting it names.

<!-- libgen:allow-name LIBGEN_MCP_HTTP: named above as the spelling this server deliberately does not use -->

"Explicitly passed" means typed, not different from the default: `--stateless=true` beats
`LIBGEN_MCP_STATELESS=0`. A value that does not parse fails startup naming the variable and the
flag it fills, rather than falling back to the default in silence — a deployment that does not
match its own configuration must not reach production looking healthy. A variable that is set
but blank counts as unset, which is what `${FOO}` expands to when the shell has no `FOO`.

| Flag                        | Default     | What it does                                                                                                                                                                                                                                                                                                                                                                                                           |
| --------------------------- | ----------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `--stateless`               | `true`      | Serve sessionless streamable HTTP. `--stateless=false` restores the legacy session transport, and clients then negotiate protocol `2025-11-25` or older.                                                                                                                                                                                                                                                               |
| `--json-response`           | `false`     | Return `application/json` response bodies instead of `text/event-stream` (SSE).                                                                                                                                                                                                                                                                                                                                        |
| `--max-request-body-bytes`  | `0`         | Cap request bodies in bytes; a request over the cap gets `413`. `0` uses the SDK default of 4 MiB. A negative value is rejected at startup — it would lift the cap entirely.                                                                                                                                                                                                                                           |
| `--trusted-origins`         | _(empty)_   | Comma-separated browser origins allowed to call this server cross-origin, as `scheme://host[:port]`. Empty refuses every cross-origin browser request; `*` accepts any, with a startup warning. A malformed entry fails startup rather than being dropped.                                                                                                                                                             |
| `--http-path`               | `/`         | URL path prefix every route is mounted under: the MCP endpoint, `GET /health` and both server-card paths. `--http-path=/libgen` makes the endpoint `POST /libgen` and the probe `GET /libgen/health`; `libgen`, `/libgen` and `/libgen/` all mean the same mount. Set it when a reverse proxy forwards its prefix instead of stripping it. A query, a fragment, a traversal segment or a percent-escape fails startup. |
| `--http-socket-mode`        | `0660`      | Permission mode for the unix socket `--http` names, as octal with or without a leading `0`. The default is owner+group read/write, so a same-host proxy reaches it by group membership and no other local account does. Refused at startup when `--http` is a TCP address, and on a platform with no file permission modes.                                                                                            |
| `--public-url`              | _(empty)_   | Origin clients reach this deployment at, e.g. `https://mcp.example.org/libgen`. Its host is the one this server answers to in the `Host` header a proxy forwards; without it, or without `--trusted-proxies` naming the proxy, a proxied request carrying a public name is refused as a DNS-rebinding attempt. A value that is not an `http`/`https` URL with a host fails startup.                                    |
| `--trusted-proxy-header`    | _(empty)_   | Header a trusted proxy fills with the address it heard the request from — `X-Real-IP` on the hosted deployment. Read only from a peer `--trusted-proxies` names; from anybody else it is text the caller wrote. Required together with `--trusted-proxies`: either flag alone fails startup.                                                                                                                           |
| `--trusted-proxies`         | _(empty)_   | Comma-separated addresses and CIDR ranges of the proxies whose `--trusted-proxy-header` is believed, e.g. `127.0.0.1/32`. The literal `unix` trusts every peer of a unix-socket listener instead, and is refused on a TCP address. An entry that is neither fails startup.                                                                                                                                             |
| `--rate-limit-rps`          | `10`        | Inbound requests per second allowed from one charged address, for the methods that reach a mirror or spend this process. `0` or less turns it off. On a listener whose every peer is this machine it is off unless `--trusted-proxies` names the proxy in front; passing it explicitly there fails startup rather than being downgraded.                                                                               |
| `--rate-limit-burst`        | `40`        | How many of those requests one charged address may make at once before the refill rate applies.                                                                                                                                                                                                                                                                                                                        |
| `--tls-cert`                | _(empty)_   | PEM certificate file. Setting it makes this process terminate TLS itself instead of leaving that to a proxy in front, which also turns on `Strict-Transport-Security`. Requires `--tls-key`; the pair is loaded at startup, so a missing or mismatched file fails there rather than at the first handshake, and re-read when the files change, so a renewal written to the same paths needs no restart.                |
| `--tls-key`                 | _(empty)_   | PEM private key file for `--tls-cert`. Both or neither — a certificate without a key is a deployment that believes it is serving TLS and is not, so the half-pair fails startup.                                                                                                                                                                                                                                       |
| `--max-inflight-per-client` | _(derived)_ | How many `download` or `read` calls one charged address may have in flight. Unset means the configured `LIBGEN_MCP_MAX_CONCURRENT_DOWNLOADS`, so the bound starts at the whole download semaphore; `0` or less turns the per-caller bound off. A separate ceiling of 64 bounds the process whatever this says, and is deliberately not configurable.                                                                   |
| `--drain-delay`             | `0`         | How long `GET /health` answers `503 draining` before the listener is closed on shutdown. `0` closes at once. Set it to at least one probe interval of whatever is in front, or the balancer learns this instance is going by the connection failing — after it has already sent work to it. Capped at five minutes.                                                                                                    |
| `--http-idle-timeout`       | `0`         | Close a kept-alive connection that has gone this long between requests. `0` closes none, which is what this server did before the flag existed. It bounds the gap between requests and never a response being written, so an SSE stream is not what it reclaims. A negative value fails startup.                                                                                                                       |
| `--session-timeout`         | `30m`       | Close a legacy stateful session that has gone this long without a request from its client; `0` closes none, leaving a client that crashed holding its session for the life of the process. Applies to `--stateless=false` only — under the default stateless transport each POST's session ends with its response, so passing it there fails startup rather than being ignored. Capped at 24 hours.                    |

**Routes, and a `404` for everything else.** The MCP endpoint is mounted on its own path
rather than as a catch-all, alongside `GET /health` and the two server-card routes; every
other path answers `404` with `{"error":"not found","mcp_endpoint":"…"}`, naming the endpoint
the caller should have asked for. Until the routes were split out the MCP handler answered
everything, so a probe for something this server does not implement — OAuth discovery is the
usual one, and the hosted deployment fielded about a hundred a day — came back
`405 Method Not Allowed` with `Allow: POST`, asserting two things that were not true: that the
route exists, and that another method would work. The `405` is still exactly right on the MCP
endpoint itself, where a `GET` or a `DELETE` is a real method error. The `404` carries the same
CORS answer as the endpoint, because a browser shown a bare cross-origin `404` reports a CORS
failure instead of the status, hiding the mistyped path the `404` exists to name.

**`/mcp` is an alias for the endpoint**, because enough clients and enough guides assume that
path. Both `/mcp` and `/mcp/` are mounted as exact matches: a bare `/mcp/` would be a
`ServeMux` subtree pattern that swallows every path beneath it, and would also make the mux
answer `/mcp` with a `301` that a POST does not follow with its body. What it means for a
client pasting a base URL is on
[HTTP server mode](http-server-mode.md#the-mcp-alias).

**Mounting under a prefix.** `--http-path` moves the whole route set — the endpoint, `/health`
and both card paths — under a prefix, for a reverse proxy that forwards its prefix verbatim
instead of rewriting it away. Under `--http-path=/libgen` the endpoint is `POST /libgen` (and
`POST /libgen/`, since a client handed a base URL may keep the trailing slash or drop it), the
probe is `GET /libgen/health`, and `/health` at the root is a `404` like anything else;
`libgen`, `/libgen` and `/libgen/` all mean the same mount. A value carrying a query, a
fragment, a traversal segment or a percent-escape is refused at startup rather than at the
first request — a server mounted on a path it can never match answers `404` to everything,
which reads as a proxy fault and is the hardest kind of misconfiguration to find.

**Two cards, because two specifications describe two documents.** Both card paths answered the
same bytes under two media types until the split, which put the older enumerating shape at the
location the newer specification reserves — a deployment that wanted to be conformant had to
shadow the route with a static file in its proxy. Each path now serves the document its own
specification describes:

| Route                               | Media type                         | Document                                                                                                                                                                                                                                                                                                                                                                           |
| ----------------------------------- | ---------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `/server-card`                      | `application/mcp-server-card+json` | The **discovery card** of SEP-2127: the registry name `io.github.jmrplens/libgen-mcp`, the running version, title, description, website and repository — and, when `--public-url` names one, a single `remotes` entry giving that URL, `"type": "streamable-http"` and the protocol versions this deployment negotiates. No primitives, no capability block, no credential header. |
| `/.well-known/mcp/server-card.json` | `application/json`                 | The **enumerating card** of the closed SEP-1649 draft: `serverInfo`, the `capabilities` the handshake negotiates, an `authentication` block and the full `tools` and `prompts` listings. Kept because the scanners that already fetch it there would otherwise start getting a `404`.                                                                                              |

The discovery card lists no tools on purpose: what a server exposes can vary by session and
configuration — `read` is not registered when `LIBGEN_MCP_SERVER_FETCH` is off — so a card that
enumerated the surface would be answering a question only a live `tools/list` can answer. The
enumerating document is where a directory gets that, and the standard pre-connection channel is
`server/discover`, which this server also answers.

The discovery card is also served at `/mcp/server-card`, byte for byte. The extension reserves
`<streamable-http-url>/server-card`, the suffix on the endpoint's URL rather than on the host,
and the endpoint answers at its `/mcp` alias as well, so a deployment published as
`https://host/mcp` would otherwise answer `404` at the one card URL a client derives from it.
`/.well-known/ai-catalog.json` is not served: an AI Catalog lists everything a host publishes,
which only the deployment knows
([Publishing an AI Catalog](http-server-mode.md#publishing-an-ai-catalog)).

`remotes` is absent unless `--public-url` is given, and that absence is deliberate: a listen
address is not an answer, since it is frequently loopback or a unix socket behind a proxy, and
publishing it would send a client somewhere it cannot go. The protocol versions the entry
declares come from the same list the version guard refuses with, so a stateful deployment never
advertises `2026-07-28` — the one version it answers `400` to. The extension asks in writing
that a card not contradict what a client observes once connected.

**A validator on both.** Each card carries a strong `ETag`, so a scanner revalidating after the
hour its `Cache-Control` allows pays for a `304` rather than for the whole document again. The
tag is the first 128 bits of a SHA-256 over the document's own bytes and over nothing else,
which is what makes it worth having behind a balancer: two replicas that rendered the same
document publish the same tag, so a client revalidating against whichever replica the balancer
picked is answered `304`. A tag minted per process — a start instant, a random string, even the
build digest — would miss on every request that changed replica, and the miss would be
invisible, because the response is still correct. The conditional handling is
[`http.ServeContent`](https://pkg.go.dev/net/http#ServeContent)'s rather than a comparison
written here: `If-None-Match` is a list, `*` is a value of its own, a `GET` uses the weak
comparison, and a proxy that compresses the response rewrites the tag it forwards as `W/"…"` —
four ways to be wrong, each of which fails silently by serving a correct `200` nobody needed.
No `Last-Modified` accompanies it: these documents are rendered at startup out of
configuration, and sending the process start instant would invite a client to compare two
replicas by it and conclude the document had changed when only the process had. `/health` gets
no validator at all — its body carries `uptime_seconds`, so it differs on every probe.

**Security headers.** Every response carries the same five headers — tool results, the health
probe, the card, the `403`, the preflight `204`, the `405` and the `404` alike — set by the
outermost middleware on the way in, so a layer beneath it that answers on its own still carries
them:

| Header                    | Value                                        |
| ------------------------- | -------------------------------------------- |
| `X-Content-Type-Options`  | `nosniff`                                    |
| `X-Frame-Options`         | `DENY`                                       |
| `Referrer-Policy`         | `no-referrer`                                |
| `Content-Security-Policy` | `default-src 'none'; frame-ancestors 'none'` |
| `Cache-Control`           | `no-store`                                   |

Nothing this server returns is ever a page — no script, no style, no frame, no form — so that
policy describes the surface rather than restricting it. The card overrides the cache header
with its own `public, max-age=3600`, since it only changes with a release.
The middleware touches neither `Vary` nor any `Access-Control-*` header: those have one writer
each, for the reason the CORS note below gives.

A sixth header joins them, and only there: `Strict-Transport-Security:
max-age=31536000; includeSubDomains` is emitted **when and only when this process terminates
TLS itself** — that is, when `--tls-cert` is set. Sent over plain HTTP it would be either a
claim the server cannot make or, on localhost, one that poisons the browser's HSTS cache for
that host and port for a year; and when a proxy in front terminates TLS, that proxy is the
layer that knows its own certificate lifetime, so it sends its own. No `preload` directive
either way: preloading is a decision about a whole domain, which one server behind it has no
standing to make on the operator's behalf.

**Request cancellation, for every client and not only the newest.** A client that disconnects
mid-call cancels the handler's context, so an abandoned mirror fetch stops instead of running to
completion. The SDK's own propagation (`PropagateRequestCancellation`) covers requests on
protocol `2026-07-28` or newer, where the POST is the whole request lifecycle: it ties the
handler's context to the HTTP request's, so an aborted POST cancels it directly — no
`notifications/cancelled` is involved, and an older client's requests are unaffected by the
option whether or not it can send that notification. So for everyone else an abandoned
`tools/call` was not a signal this server dropped: nothing was signaled at all, and the handler
kept working. Here that handler is usually a download, holding one of
`LIBGEN_MCP_MAX_CONCURRENT_DOWNLOADS` slots and a temp-cache slot and spending the shared
outbound bucket, for megabytes nobody will read — while the callers still waiting queue behind
it.

So each POST is stamped with a process-internal token naming its own request context, and each
call it carries runs under a context that ends when the POST does. Binding to the POST is exact
rather than a guess: this server configures no `EventStore`, so a response can only be written
to the stream that carried its request — there is nothing to replay from, and in stateless mode
no second request to replay onto. When the POST ends, the answer has nowhere left to go.

Notifications are exempt, because no POST waits for one and their handlers may legitimately
outlive it. A request carrying no token is left alone, which is stdio — where a client that goes
away closes the pipe and the transport read failure cancels everything in flight — and the
in-memory transport the server card is built over. The token is stamped by the server, never
read from the caller: any inbound value under that name is overwritten on a POST and deleted on
every other method, so a client cannot name somebody else's request.

This and the wall-clock cap (`LIBGEN_MCP_ACTION_TIMEOUT`) cover different halves of the same
resource: one ends a call whose client went away, the other a call whose client is still
waiting.

**Origin validation.** A state-changing POST that a browser sends from another origin is
refused with `403`, which the transport spec requires of every streamable HTTP server to
prevent DNS rebinding. The check is the standard library's, so its shape is worth knowing:
safe methods are always allowed, and so is any request carrying neither `Sec-Fetch-Site`
nor `Origin` — that is every non-browser client, from a desktop host to `curl`. What it
stops is exactly the case the requirement names.

**Naming an origin makes it usable, not merely allowed.** Validating the `Origin` header
and refusing every origin are not the same instruction, so `--trusted-origins` names the
browser origins this deployment vouches for. For those the server also answers the
preflight `OPTIONS` itself — `204` with the allowed methods and the requested headers
echoed back — and sets `Access-Control-Allow-Origin` on the response, echoing the origin
rather than answering `*`, since a browser rejects the wildcard on a credentialed request.
`Access-Control-Expose-Headers` names `Mcp-Session-Id`, which a browser cannot read
otherwise and which only `--stateless=false` emits. An origin that is not named falls
through to the validation above and is refused exactly as before.

Without that answer the endpoint advertises access it does not grant: a reverse proxy
that replies to the preflight itself tells the browser the request is allowed, and the
POST that follows is then refused by the server. Whatever answers the preflight, the
allowlist has to agree with it.

**One layer answers CORS, never two.** If a reverse proxy in front of this server adds its
own `Access-Control-Allow-Origin`, the response leaves with two of them and a browser
rejects it outright — _"the header contains multiple values … but only one is allowed"_ —
which is worse than either layer alone, because a lone `*` from the proxy at least worked
for uncredentialed requests. `curl` reports `200` throughout and will not show you this.
So a deployment that sets `--trusted-origins` must drop the CORS block from its proxy in
the same change, and if the two cannot be coordinated, drop the proxy block first: that
returns the endpoint to refusing browsers, which is at least consistent.

**A refusal on the endpoint is shaped like a JSON-RPC error.** Every gate in front of the MCP
endpoint — the `Host` check, the cross-origin protection, the protocol-version check — answers
`application/json` with a `jsonrpc`/`error` body carrying the id of the call it refuses, rather
than the plain text `http.Error` writes. The reason is not tidiness: a client handed a `4xx`
whose body is not a recognizable JSON-RPC error is told by the transport specification to
conclude it is talking to an initialization-era server, so it downgrades to the withdrawn
HTTP+SSE transport and issues a `GET` — which a stateless deployment answers `405`. It ends
with no transport at all instead of the one retry a readable error would have given it. An
opaque refusal therefore turns a configuration mistake into a false protocol diagnosis.

The id is echoed exactly as it arrived, and the member is **omitted** rather than sent as
`null` when there is none: under `2026-07-28` a `RequestId` is a string or an integer, so
`null` fails schema validation — and the failure it produces is the very downgrade above. The
codes mirror their HTTP status times `-100` (`-40300` for `403`), which lands outside the range
JSON-RPC and MCP reserve; the one exception is `-32022`, which the MCP specification itself
defines for an unsupported protocol version and which carries
`data.supported` — what this deployment negotiates — and `data.requested`.

That list is the SDK's own, narrowed the way the SDK narrows it: every revision at or above
`2026-07-28` needs a stateless transport, so a `--stateless=false` deployment does not offer
one. It is read from the SDK rather than copied, so a toolchain bump moves it instead of
leaving a constant that advertises a version nothing serves.

Off the endpoint nothing changes. The `404` answers a scanner rather than a client and already
names the endpoint, and the server card is a public document with no session behind it.

**The binary probes itself.** `libgen-mcp --healthcheck` finds the running instance on this
machine, reads its listener off its own command line and asks `/health`, and
`libgen-mcp --shutdown` asks every other instance of this binary on the machine to exit. They
share a process lookup, which is why they arrived together: the dependency on a process list is
the cost, and one consumer would not have justified it. What each exits with, and why the image
runs the first as its `HEALTHCHECK` rather than a `curl` line, is on
[HTTP server mode](http-server-mode.md#probing-an-instance-that-is-already-running).

This is **not** `cmd/probe`, which is a maintainer's live diagnostic against the real mirrors.

**`GET /health` answers `200` while the server is serving**, with `status`, `version`, `commit`,
`build`, `config_digest`, `started_at` and `uptime_seconds`. `build` is the one string a display
wants: the release this binary is closest to plus the short commit, so a tag build and a build
from `main` read comparably where `version` alone gives one a plain number and the other a Go
pseudo-version with a timestamp in it. What `config_digest` covers, why a monitor should watch
`started_at`, and how the endpoint behaves on shutdown are on
[HTTP server mode](http-server-mode.md#the-configuration-digest).

**One caller's share is bounded twice**, and both bounds are per charged address: a token bucket
on the methods that reach a mirror or spend this process (`--rate-limit-rps`,
`--rate-limit-burst`), with `tools/list` on a bucket of its own so that draining the call bucket
never costs a caller their discovery; and a ceiling on how many `download` or `read` calls one
caller may have in flight (`--max-inflight-per-client`), with a non-configurable process-wide
ceiling of **64** behind it, since the per-caller one multiplies by however many callers there
are. The methods that reach nothing are not metered at all: `initialize`, `prompts/list`, the
notifications, and the resource methods and `completion/complete`, which already answer `-32601`.

Neither bound is worth more than the identity underneath it, and on two of the three deployment
shapes there is no per-caller identity to bound. That, the figures, the per-address table's
eviction policy and the startup refusal are on
[HTTP server mode](http-server-mode.md#what-identity-this-deployment-has).

**Behind both sits a bound on the process itself**: how many calls it holds open at once, and
how many stateful sessions it keeps, both derived at startup from the descriptor limit it runs
under and set by no flag, because a call queued behind the outbound bucket holds its connection
for as long as the queue takes. The figures, what counts and how a full process refuses are on
[HTTP server mode](http-server-mode.md#what-the-whole-process-may-hold).

A refused `tools/call` comes back as a **successful** JSON-RPC result flagged `isError`, so the
model gets a structured diagnostic and the agent loop can back off; the other three have no error
flag of their own, so their refusal is a JSON-RPC error with code `-42900`, mirroring HTTP 429 the
way the transport gates' codes mirror their statuses. Refusals are reported at most once per ten
seconds, with a count of everything the line stands for — their rate is the arrival rate minus the
limit, so one line each would be a flood.

**Which `Host` this server answers.** Every MCP server is asked to refuse a `Host` it does not
serve, against DNS rebinding: an attacker resolves a name they control to the address a server
listens on, and a browser they have already loaded then reaches it under that name. The rule
the SDK applies is that a connection **accepted on** a loopback address may only carry a
loopback `Host` — and the address it looks at is the connection's, not the bind, so a wildcard
bind reached over `127.0.0.1` is caught by it exactly as a loopback bind is. That is every
reverse-proxy recipe this server is deployed behind: the proxy forwards the client's `Host` and
connects over loopback. What to set so a proxied request is not refused is on
[HTTP server mode](http-server-mode.md#the-name-clients-use-and-why-a-proxied-request-is-refused-without-it).

So this server answers the question itself, with the deployment's own flags in hand, and the
SDK's copy is switched off in `internal/transport` — **in the same change, because either half
alone is wrong**. It answers to the loopback names, the host `--http` binds when it names one,
the host `--public-url` advertises, and anything a peer in `--trusted-proxies` forwards. A
request carrying no `Host` at all is served: no browser omits it, and what does is a health
check — HAProxy's `option httpchk` sends none unless one is configured, and refusing it marks
a working instance down. A unix socket declares no host and answers any, since no name
resolves to a file on disk.

A bind that names a host is the strict case rather than the lenient one: the operator named an
interface, so an undeclared `Host` is refused whatever address the request arrived on. A
wildcard bind names none and falls back to the SDK's rule, which is why a proxied wildcard
bind still needs one of the two flags. The refusal names both.

The check is mounted on the MCP endpoint alone. `/health` is what a balancer and a container
runtime probe, the server card is a public document, and neither executes anything a rebinding
attack could want.

**Which caller a request is charged to.** One process serves everybody: one mirror manager,
one `libgen.Client`, one outbound rate limiter, one cache. Nothing is per-caller today, and
what is added later has to key on something — so there is one answer to _who is this_ rather
than one per feature, and it is the address the connection came from. Behind a proxy that
address is the proxy's, which `--trusted-proxy-header` and `--trusted-proxies` correct; the
header is read **only** from a listed peer, because from anybody else it is text the caller
wrote. The reasoning is recorded in
[One server for every caller](decisions/2026-09-17-one-server-for-every-caller.md), and what
to set for each deployment shape is on
[HTTP server mode](http-server-mode.md#what-identity-this-deployment-has).

**Proxy buffering, and the response is what decides.** A response that _is_ an SSE stream carries
`X-Accel-Buffering: no`, which the transport spec asks servers to send: without it, an
nginx-class reverse proxy accumulates events in a buffer instead of forwarding them. That matters
here because the POST response stream is a real stream — `download` and `read` emit
`notifications/progress` on it while a file is being fetched, and a buffering proxy would hold
every one of those events until the transfer finished.

The decision is taken from the committed `Content-Type`, not from the request's `Accept`. The SDK
answers a stream to a bare `*/*` — curl's default and several HTTP libraries' — so a test on the
literal `text/event-stream` in `Accept` missed exactly the clients most likely to be used to try
the endpoint out: they got a real stream with no header at all. (It requires `Accept` to cover
both `application/json` and `text/event-stream`, so a bare `text/*` is refused with `400` and
never reaches the question.) The header is scoped to the MCP endpoint; `GET /health` and the
server card do not carry it.

**A silent stream is kept alive.** Every 25 seconds without a write, a stream receives an SSE
comment: a line starting with `:` carries no field, so a conforming reader discards it without
producing an event. Two writers share the job. The SDK keeps alive the stream that answers a
`POST`, with a bare `:`, from before the call's first event, so the headers of a silent call go
out after 25 seconds at the latest; the server sets the interval. The server itself keeps alive
the session's standalone `GET` stream, with `: keep-alive`. Clearing this end's write deadline keeps the server from
timing the stream out; it does nothing about the hops in between, and nginx closes an idle
upstream response at `proxy_read_timeout`, 60 seconds by default. These streams are legitimately
silent for that long: a resolve may spend `LIBGEN_MCP_RESOLVE_BUDGET` before the first
notification, and a transfer may go `LIBGEN_MCP_DOWNLOAD_STALL_TIMEOUT` between them. The
interval leaves room for two frames inside the tightest of those windows, and a stream that has
written recently is skipped rather than padded.

**The listener's write timeout, and where it does not apply.** `http.Server.WriteTimeout` is 60
seconds, which guards a peer that opens a connection and then stops reading. It bounds the whole
handler rather than the write, so on the MCP endpoint it would sever a tool call doing exactly
what it was asked to do — a download under `--json-response` answers once, at the end, and the
wall-clock cap on one call defaults to an hour. So the endpoint clears it, in both modes, and
every other route keeps it: `/health`, both card paths and the `404` are small bodies with no
business taking a minute to write.

**Cache hints.** `tools/list`, `prompts/list` and `server/discover` carry a
[SEP-2549](https://github.com/modelcontextprotocol/modelcontextprotocol/pull/2549) hint of
`ttlMs: 3600000` (one hour) at the default `cacheScope: "public"`. The catalog is compiled
into the binary and identical for every client — no authentication, no per-client filtering —
so a shared intermediary may cache it too.

**Elicitation.** A stateless session starts from default initialization parameters, so a
**legacy** client is not seen as supporting elicitation and the download-consent question
falls back to its deterministic default. Clients on protocol `2026-07-28` use the MRTR
ask/answer flow carried in the tool result itself, which needs no session and keeps working.
Serve with `--stateless=false` if you must keep the old elicitation path for legacy clients.

**Handshake metadata.** `Implementation` carries `Title`, `Description`, `WebsiteURL` and a
brand icon alongside `Name`/`Version`; `ServerOptions.Instructions` gives a
connecting model the one thing no single tool's `Description` documents on its own — how
`search`, `get_details`, `download` and `read` chain together, and that four prompts wrap
them into ready-made workflows. On protocol `2026-07-28` and later (SEP-2575), the whole
`Implementation`, icons included, rides in every response's `_meta`, not just the handshake —
a legacy client on `2025-11-25` or older still gets it only once, in the `initialize` result.
`make audit-tokens` (`cmd/audit_tokens`) excludes icons from its context-window figure
entirely: a client's own UI reads them, never the model.

### Icons

Every icon — the brand mark on `Implementation`, one per tool, one per prompt — is a
three-entry `[]mcp.Icon` built by `internal/toolutil`:

| Entry | Format | `Sizes` | `Theme`  | For                                  |
| ----- | ------ | ------- | -------- | ------------------------------------ |
| 1     | SVG    | `any`   | _(none)_ | Clients that accept `image/svg+xml`  |
| 2     | WebP   | `16x16` | `light`  | Clients that reject SVG, light theme |
| 3     | WebP   | `16x16` | `dark`   | Clients that reject SVG, dark theme  |

That order is a contract, not an accident: `icons[0]` is always the SVG, `icons[1]` the
light-theme WebP, `icons[2]` the dark-theme one — on every tool, every prompt and the brand
mark alike, in `tools/list`, in `prompts/list`, in the `_meta` SEP-2575 attaches to every
response, and in the server card, which publishes the arrays verbatim. Select by `mimeType`
and `theme` if you can, but a consumer that reads positionally — a registry rendering
`icons[0]` as its thumbnail, say — can rely on the SVG staying first.
`internal/toolutil/icons_test.go` pins the shape entry by entry, so the order
cannot change without a test failing first.

The SVG is authored by hand and uses `currentColor`, so one themeless entry adapts to any
client theme. The raster pair exists because a client can support icons and still refuse this
one: VS Code Copilot's MIME allowlist admits `image/webp` but not `image/svg+xml`, so an
SVG-only icon silently failed to render there. A raster cannot inherit the theme's color, so
it needs the light/dark pair the SVG does not.

The WebP files under `internal/toolutil/icons/webp/` are **generated and committed**, not
built: `make gen-icon-webp` (`cmd/gen_icon_webp`) parses `icons.go` for its `svg<Name>`
constants, substitutes `currentColor` for a near-black or near-white glyph, and rasterizes
each via `rsvg-convert` + `cwebp`. That needs librsvg and libwebp on `PATH`, which is exactly
why it is not a CI gate — the assets are in the repository, so ordinary builds and CI never
invoke it. Run `make check-icon-webp` after editing an icon to confirm the committed assets
still match.

The fallbacks are not free, and the brand mark is where it shows: measured as serialized
JSON, it grows from 477 to 1,028 bytes, and under SEP-2575 that rides in **every** response,
not just the handshake. Lossless WebP at 16×16 is what keeps the figure that low — it beat
optimized PNG by roughly a third on this icon set, JPEG has no alpha channel, and GIF's
1-bit alpha would band the antialiased edges. The four tool icons add ~4.5 KB to `tools/list`,
which is paid once per listing and is covered by the SEP-2549 one-hour cache hint.

**No param-header routing.** Tool arguments are passed in the JSON-RPC body only: nothing on
this surface carries an [SEP-2243](https://github.com/modelcontextprotocol/modelcontextprotocol/pull/2243)
`x-mcp-header` annotation. Annotating `md5` is the obvious candidate and is deliberately not
done — the annotation obliges the client to mirror the value into an `Mcp-Param-Md5` header
and the server to reject the call without it, which browser-based clients structurally cannot
satisfy. See
[the decision record](decisions/2026-07-31-no-param-header-routing.md) for the measurements.

### Telemetry

Off unless `LIBGEN_MCP_TELEMETRY` says otherwise, and off is the default for privacy rather
than for cost: instrumenting a deployment is a decision about that deployment's own users.
Everything about the exporters — endpoint, headers, protocol, timeouts, sampling, resource
attributes — comes from the standard `OTEL_*` variables the SDK reads itself.
[Configuration](configuration.md#http-listener) lists the variables; this is what the signals
say.

**One span and one duration per MCP request**, recorded by a middleware sitting beneath the
panic guard, so the resource refusal, the cache hints, the per-caller trio and the handler are
all inside one measured request. The span is `SERVER` kind and is parented from the trace
context in `params._meta` rather than from the transport, which is the convention's own
instruction: one MCP request can be served by several HTTP requests when a client retries, and
one streamable HTTP request can carry more than one MCP request, so parenting to the transport
attaches an operation to whichever round trip happened to carry it. The ambient HTTP span is
attached as a **link** instead, so "which request carried this" stays answerable.

**The source chain is the reason it is worth its cost here.** A download that succeeded through
the first source and one that succeeded through the fourth are the same result to a caller and
completely different to whoever has to decide whether a mirror is dying — and the chain is the
only layer that knows. Every attempt is recorded, so `libgen_mcp.source` names the one that
served and `libgen_mcp.source_attempts` says how much of the chain it cost.
`libgen_mcp.mirror_host` names the catalog mirror, as a bare host and never a URL: a resolved
file URL on the member path is itself a working credential.

**A refusal is recorded from where it is decided**, because a refusal travels as a successful
JSON-RPC response carrying a failure meant for the model — from outside the handler it is
indistinguishable from a call that ran and succeeded, which is exactly what it would look like
on the metric. The reasons are a closed set, because the value lands on a metric dimension and
a dimension cannot be withdrawn without breaking every dashboard built on it:

| Reason                | What decided it                                                                                                              |
| --------------------- | ---------------------------------------------------------------------------------------------------------------------------- |
| `consent_declined`    | The user answered no to a download prompt.                                                                                   |
| `source_not_in_chain` | The caller named a source this deployment does not have enabled.                                                             |
| `download_too_large`  | The size cap refused a transfer.                                                                                             |
| `download_stalled`    | No bytes arrived for the stall window.                                                                                       |
| `blocked_address`     | The outbound destination guard refused a host.                                                                               |
| `invalid_params`      | An argument was rejected before any work was done.                                                                           |
| `rate_limited`        | The per-caller inbound rate limit refused a method.                                                                          |
| `inflight_ceiling`    | A ceiling on calls in flight refused one: per caller or per process on heavy calls, or the process's own on every held call. |
| `action_timeout`      | The wall-clock cap on one tool call ended it.                                                                                |

A source skipped for cooldown is deliberately **not** on that list. Cooldown here is routing
rather than refusal: the chain either passes over a cooled source and continues, or — when
every supporting source is cooled — bypasses the cooldown and tries anyway. Neither declines a
call, so a reason recorded there would mark calls that succeeded as refused.

**Nothing about a caller ever reaches a metric.** Every distinct label combination is a time
series somebody stores and pays for, and a per-caller dimension is unbounded by construction:
on a public endpoint it grows with the internet. The span carries what the identity policy
allows, because a span has no series budget. The same reasoning bounds a name the caller chose:
a `prompts/get` for a prompt that does not exist would otherwise record the invented name as a
dimension value, letting any client mint one time series per string it types — so a name whose
call failed validation is recorded on the metric as `_OTHER` and kept exactly on the span.

**The HTTP layer has a span of its own, outermost.** The MCP span starts inside the handler, so
it never exists for a request one of the guards answered instead of forwarding — a `Host` the
deployment never declared, a cross-origin POST, a body over the cap, an unknown path. That
leaves an operator of a published endpoint unable to see the traffic they most need to watch, so
this one covers host validation, CORS, the body cap and the handler, and a refusal is visible as
a status code without ever reaching the MCP instrumentation.

It records no route and no `url.path`: on a published endpoint the path is whatever a scanner
sends, so `/wp-admin.php` and ten thousand friends would each mint a series. Method and status
answer what an HTTP-level view is for; what was called is on the MCP span. The method itself is
bounded, because `net/http` accepts any token as one — anything the convention does not name is
recorded as `_OTHER`, with the original kept on the span alone and truncated, since this layer
runs before every guard and the header budget is a megabyte.

A `4xx` leaves the span status unset, which the convention makes a MUST for a server span: a
refused `Host` is the server working correctly. A `5xx` takes the error status, with no
description — any text there would come from a handler this layer cannot see.

**`GET /health` is excluded**, by exact path under the configured mount. A balancer polls it at a
fixed interval forever, so a span per probe would bury every real request, and the route answers
a two-line handler that can only fail by the process being gone — which the probe itself already
reports.

**A caller cannot switch off the recording of its own refusal.** Every caller of a published
endpoint is anonymous, and the default sampler is `ParentBased(AlwaysOn)`, so a `traceparent`
with the sampled flag cleared would make this span non-recording — including the span for the
refusal that caller is about to receive. The flag is ignored unless `OTEL_TRACES_SAMPLER` names a
sampler, which is a decision the operator took deliberately and keeps. A blank value is not that
decision: an orchestrator injects one for a setting nobody provided, and the SDK rejects it too.

**Every outbound fetch is a child span**, recorded at the one chokepoint each source, probe,
mirror lookup and redirect hop already inherits — `netguard`'s client — so a source added later
is instrumented without anybody remembering to instrument it. It records the method, the host,
the port, the scheme and the status, **and never `url.full`**: a download URL frequently carries
the md5 or the DOI in its path, a Sci-Hub or Anna's URL names the item outright, and a resolved
member URL is a working credential. That is the same value the identity policy protects and the
same one the transport-error redaction declines, so shipping it here would be a third door into
one disclosure.

A `4xx` or `5xx` is **not** a span error. A source that does not have an item answers `404` and
the next one serves it, so following the convention's SHOULD there would paint every ordinary
failover red. A transport error is the only failure this layer counts, and its text is not
recorded — `net/http` prints the whole request URL in a `*url.Error`, which would put the URL
back on the span by another route.

The metric bounds the host it names. The mirror list is discovered and rotates, and an
open-access index hands back a publisher's own URL that this server then fetches, so the host on
an outbound request is frequently chosen by a third party; anything outside the set this
deployment is configured to reach is recorded as one bucket, and the port rides with the host so
a bounded address beside an unbounded port cannot move the same cardinality one column over. The
span still carries the real endpoint, because a span has no series budget. A View with an
attribute filter would drop the label in the SDK instead, and is deliberately not used: bounding
the value here means it is never recorded at all, where a filter removes it from the aggregation
and **still lets it reach a collector through exemplars**. A View is a cardinality mechanism,
not a privacy one.

**Nothing propagates outward.** Every outbound request has its `traceparent`, `tracestate` and
`baggage` removed, and baggage is cleared from its context. Both halves are needed: the context
so nothing downstream can inject from it, the headers so an injection that already happened does
not survive. This is where the server differs from its sibling, which keeps `traceparent`
because its single downstream is the instance the operator named. Here the downstreams are
dozens of third parties and several are named _by another third party_ — a publisher link
deposited with Crossref, a repository URL republished by an open-access index, a
`citation_pdf_url` scraped off a page — so a `traceparent` injected toward one hands a stable
correlation handle to somebody the operator did not choose and cannot audit. The revisit trigger
is an operator-instrumented egress proxy in front of these requests, which would be a downstream
they do choose.

**A session is measured only where a session is a real span of time**: stdio, where it is the
process lifetime, and `--stateless=false`, where it is what an `Mcp-Session-Id` names. Under
the stateless default each POST is its own session, so a session duration would be a histogram
of request durations under a second name. There is a third skip, and it is not obvious: a
stateful transport also creates a throwaway session for the `server/discover` probe a current
client sends before it handshakes, which would put a near-zero sample in for every client that
connects. A session is observed only once it has carried an `initialize`, which is the SDK's
own discriminator — it persists `InitializeParams` only when the transport can serve the
protocol.

### Vendor surface

Everything this server puts on the wire that the MCP schema does not define, and the slot it
occupies:

| What                                                       | Where it rides                                                             | Slot                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| ---------------------------------------------------------- | -------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| The server card documents                                  | `GET /server-card`, and the legacy `GET /.well-known/mcp/server-card.json` | Vendor documents, never JSON-RPC messages, and two different ones. `/server-card` carries the identity-only discovery card of SEP-2127, served as `application/mcp-server-card+json`; the `.well-known` path carries the enumerating card of [SEP-1649](https://github.com/modelcontextprotocol/modelcontextprotocol/pull/1649), the closed draft it descends from, and is kept only because scanners already fetch it there. Neither is a specification this server can claim conformance to. The standard pre-connection channel is `server/discover`, which this server also answers. |
| `next_steps`, and the "💡 Next steps" block that mirrors it | tool result                                                                | Result content — a field of the tool's own `outputSchema`, not a protocol extension.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                     |
| Markdown where the serialized JSON would go                | tool result `content`                                                      | A deliberate deviation from a SHOULD: the tools spec asks a tool returning structured content to also return the serialized JSON in a text block. This one returns Markdown instead — that channel is for the person reading the transcript, and repeating the JSON would double every payload for a reader that already has it in `structuredContent`.                                                                                                                                                                                                                                  |
| `GET /health` and its JSON body                            | its own HTTP path                                                          | Outside MCP entirely: the transport spec governs the MCP endpoint, not the rest of the origin.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                           |
| The icon entry order                                       | icon arrays                                                                | See [Icons](#icons); the fields themselves are standard.                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |

Nothing else is ours, and the gaps are the point. There is not one vendor `_meta` key on the
wire — the only `_meta` is the SDK's own `io.modelcontextprotocol/serverInfo` (SEP-2575). The
binary requires no custom request header, and every response header it sets is a
standard one: `Content-Type`; the five security headers every response carries
(`X-Content-Type-Options`, `X-Frame-Options`, `Referrer-Policy`,
`Content-Security-Policy` and `Cache-Control`, the last of which the card
overrides with a lifetime of its own), plus `Strict-Transport-Security` on the
listeners that terminate TLS; the card's CORS pair; and the transport
spec's `X-Accel-Buffering: no` on a response that negotiates SSE. None of them is
vendor-defined — the security set is as standard as the rest, understood by every
browser that reads it, and named in a spec that is not ours. Tool schemas use standard JSON Schema
vocabulary only; `annotations` carries the five standard `ToolAnnotations` fields;
`ttlMs`/`cacheScope` are SEP-2549 fields set only on the result types that define them; and
the download consent question uses the standard SEP-2322 `InputRequests`/`InputResponses`.
`ServerCapabilities.experimental` and `extensions` — the schema's own home for _declaring_
vendor behavior — are unused, and are where anything new would go.

To check a deployment behaves as described, run `make validate-http-stateless` (or
`scripts/validate-http-stateless.sh docker` to exercise the container entrypoint): it starts
a real server and asserts each guarantee above over the wire.

`make test-e2e-http` asks the same question exhaustively. It builds the binary, starts it
with each flag it exercises in turn — one changed at a time from the shipped
defaults, not their cartesian product — and drives it over a socket — the cross-origin decision,
both preflights, the resource guard, every limit, the raw-socket attacks Go's own client
refuses to send, a misbehaving mirror, and `SIGTERM`. Where it can, it runs a real nginx in
front rather than modelling one, because the failure that matters most there — the server's
CORS headers and the proxy's colliding into a response a browser rejects and `curl` reports
as `200` — does not appear against a stand-in. It runs on every pull request, and it gates
the release: nothing is tagged, built or pushed if the transport regressed.
