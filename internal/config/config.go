package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmrplens/libgen-mcp/v2/internal/logging"
)

// maxDownloadBytesLimit is the allowed ceiling for MaxDownloadBytes (50 GiB).
const maxDownloadBytesLimit int64 = 50 * 1024 * 1024 * 1024

// maxTimeout is the allowed ceiling for Timeout.
const maxTimeout = 10 * time.Minute

// maxStallTimeout is the allowed ceiling for DownloadStallTimeout.
const maxStallTimeout = time.Hour

// maxResolveBudget is the allowed ceiling for ResolveBudget. It matches
// maxTimeout numerically but is its own constant, because the two bound
// unrelated things and must be free to move apart.
const maxResolveBudget = 10 * time.Minute

// maxMirrorProbeInterval is the allowed ceiling for MirrorProbeInterval.
const maxMirrorProbeInterval = 24 * time.Hour

// maxStartRetryWait is the allowed ceiling for a single start-retry wait, and
// maxStartRetries caps how many waits the schedule may list.
const (
	maxStartRetryWait = 10 * time.Minute
	maxStartRetries   = 20
)

// Config groups the server configuration read from the environment.
type Config struct {
	Mirror      string // LIBGEN_MIRROR: mirror tried first, e.g. https://libgen.li
	DownloadDir string // LIBGEN_MCP_DOWNLOAD_DIR: download destination
	// Timeout is the deadline for ONE HTTP request that asks a question — a catalog
	// search, a details lookup, a mirror health probe, a single hop made by a
	// download source. LIBGEN_MCP_TIMEOUT, a Go duration.
	//
	// It never applies to the transfer of a file: the download client carries no
	// timeout at all, and a stream is governed by the request context and the
	// progress-resetting DownloadStallTimeout. Shortening this therefore cannot cut
	// a large download short — it only decides how long a question may hang before
	// this server gives up on the mirror and tries the next one.
	//
	// That distinction is why the default is short. Every request it covers has
	// failover behind it, and a live run measured three separate requests hanging
	// for the full 30 seconds it used to allow, each followed by another mirror that
	// answered immediately: 90 seconds of nothing, 10% of all the time the tools
	// spent in that run. A deployment on a slow link can raise it.
	//
	// It is NOT the budget a whole download source gets to resolve an item — that
	// is ResolveBudget, and the two are deliberately separate. See its doc.
	Timeout time.Duration
	// MirrorProbeInterval is how often the background liveness probe refreshes
	// each candidate mirror. LIBGEN_MCP_MIRROR_PROBE_INTERVAL, a Go duration;
	// 0 disables active probing (ranking still follows real request outcomes).
	// Default 10m.
	//
	// The probe exercises the search parser and the download route from this
	// deployment's own network, so a mirror that answers a homepage but stalls on
	// search, serves a browser challenge or has changed layout is marked
	// unhealthy instead of being trusted. A zero value in a hand-built Config
	// disables the background loop, which keeps unit tests off the network.
	MirrorProbeInterval time.Duration
	// ResolveBudget is the wall-clock budget ONE download source gets to turn an
	// item into a direct URL, however many sequential hops that takes, before the
	// chain abandons it and moves to the next source.
	// LIBGEN_MCP_RESOLVE_BUDGET, a Go duration. Default: 30s.
	//
	// It is its own setting rather than a reuse of Timeout because the two bound
	// different things. Timeout bounds one request, and it is short on purpose:
	// every request it covers has an alternative mirror behind it, so hanging is
	// pure loss. A resolve is a whole multi-hop conversation — Sci-Hub fetches an
	// article page and then the embedded file URL, Anna's Archive walks a member
	// download page — so a source that legitimately needs three hops needs three
	// times one request's worth of time. Deriving the budget from Timeout coupled
	// them, and shortening Timeout to 10s silently cut every source's resolve
	// budget from 30s to 10s with it, which can strike a slow multi-hop source out
	// of a chain it would have served.
	//
	// A non-positive value disables the bound, leaving a resolve to run under the
	// caller's context alone; Validate rejects that from the environment, so only
	// a Config built in code (a test) can select it.
	ResolveBudget          time.Duration
	LogLevel               slog.Level // LIBGEN_MCP_LOG_LEVEL: log level (debug/info/warn/error)
	RateRPS                float64    // LIBGEN_MCP_RATE_RPS: allowed requests per second
	RateBurst              int        // LIBGEN_MCP_RATE_BURST: maximum limiter burst
	MaxDownloadBytes       int64      // LIBGEN_MCP_MAX_DOWNLOAD_BYTES: maximum download size in bytes (0 = no limit)
	MaxConcurrentDownloads int        // LIBGEN_MCP_MAX_CONCURRENT_DOWNLOADS: simultaneous downloads
	RetryAttempts          int        // LIBGEN_MCP_RETRY_ATTEMPTS: retries per request
	UnpaywallEmail         string     // LIBGEN_MCP_UNPAYWALL_EMAIL: contact email required by the Unpaywall API
	ScihubHosts            []string   // LIBGEN_MCP_SCIHUB_HOSTS: ordered Sci-Hub mirror hosts (comma-separated, bare host, no scheme)
	AnnasKey               string     // LIBGEN_MCP_ANNAS_KEY: optional Anna's Archive account secret enabling the member fast-download API; empty keeps the annas source keyless (IPFS only)
	CoreKey                string     // LIBGEN_MCP_CORE_KEY: optional CORE (core.ac.uk) API key enabling the core open-access source; empty leaves the core source out of the chain, mirroring how an empty Unpaywall email disables unpaywall
	OpenAlexKey            string     // LIBGEN_MCP_OPENALEX_KEY: optional OpenAlex API key, sent on every OpenAlex request (the openalex download source and search provider) to draw on the key's daily budget instead of the keyless per-address one; empty keeps both keyless
	Sources                []string   // LIBGEN_MCP_SOURCES: enabled download sources (comma-separated names; empty = all enabled)
	// ActionTimeout bounds one tool call's handler on both transports.
	// LIBGEN_MCP_ACTION_TIMEOUT, a Go duration; 0 disables it.
	//
	// It is the only wall clock on a call. ResolveBudget bounds one source's
	// attempt to turn an item into a URL, and DownloadStallTimeout ends a
	// transfer whose host has gone silent — neither ends one that is merely
	// slow, and a mirror trickling below the stall window holds a
	// concurrent-download slot indefinitely. See DefaultActionTimeout for where
	// the default comes from.
	ActionTimeout time.Duration
	// StdioMaxLineBytes bounds one inbound JSON-RPC line on the stdio
	// transport. LIBGEN_MCP_STDIO_MAX_LINE_BYTES, a byte count.
	//
	// The default matches what an HTTP deployment refuses with
	// --max-request-body-bytes left at 0, which is the SDK's 4 MiB, so the two
	// transports refuse the same messages rather than one being quietly
	// stricter. The SDK's own line default is 16 MiB; raising this is the
	// operator's call, and a client that genuinely sends larger messages is the
	// case it exists for.
	StdioMaxLineBytes int
	// RemoteDownloads forces the download tool to always return a direct link (a
	// resource_link + resolved object) instead of saving a file, regardless of
	// transport. LIBGEN_MCP_REMOTE_DOWNLOADS, a bool. HTTP (`--http`) implies it;
	// set it for a hosted stdio deployment (e.g. behind mcp-proxy) whose disk the
	// client cannot reach, so downloads are delivered as links the client fetches.
	RemoteDownloads bool
	// ServerFetch governs whether this deployment may pull a file's BODY over its
	// own internet connection — the read tool's fetch-to-temp, and the download
	// tool's save-to-disk. LIBGEN_MCP_SERVER_FETCH, a bool, held as a tri-state:
	// nil means the operator said nothing, so the transport picks the default
	// (see ResolveServerFetch). It never gates resolving a link or querying a
	// catalog; ErrServerFetchDisabled in internal/libgen records why.
	ServerFetch *bool
	// DownloadStartRetryWaits is the staged wait schedule between attempts to get a
	// download to BEGIN (resolve + connect + first bytes). LIBGEN_MCP_DOWNLOAD_START_RETRY_WAITS,
	// a comma-separated list of Go durations. len(waits) waits means len(waits)+1
	// attempts. Default: 5s,5s,5s,10s,10s,10s,15s (8 attempts over ~60s).
	DownloadStartRetryWaits []time.Duration
	// DownloadStallTimeout is how long a download waits on a host that sends
	// nothing. It covers the wait for the response, one window for the request and
	// each redirect hop, and then every gap in the body, and it resets on each
	// received byte: a download is aborted only when NO bytes arrive for this long,
	// never merely for being slow. Before the first byte it is a failure to start,
	// which the retry schedule and the next source handle.
	// LIBGEN_MCP_DOWNLOAD_STALL_TIMEOUT, a Go duration. Default: 60s.
	DownloadStallTimeout time.Duration
	// ReadMaxChars is the max characters the read tool returns per call by
	// default, used when a call omits max_chars. LIBGEN_MCP_READ_MAX_CHARS.
	ReadMaxChars int
	// ReadDefaultPages is the default max PDF pages per read call, used when a
	// call omits max_pages. LIBGEN_MCP_READ_DEFAULT_PAGES.
	ReadDefaultPages int
	// ReadCacheBytes is the total-size cap of the FetchToTemp temp cache:
	// downloaded read files past this aggregate size are evicted (least-recently
	// used first, never while a read holds a reference). LIBGEN_MCP_READ_CACHE_BYTES.
	ReadCacheBytes int64
	// ReadCacheTTL is how long an unreferenced FetchToTemp temp file lingers
	// before eviction, so successive pages of one read reuse a single fetch while
	// idle files are reclaimed. LIBGEN_MCP_READ_CACHE_TTL.
	ReadCacheTTL time.Duration
	// EnrichEnabled is the deployment kill-switch for get_details' opt-in metadata
	// enrichment (Crossref/OpenLibrary). LIBGEN_MCP_ENRICH, default true: a
	// deployment sets it false to forbid enrichment entirely, regardless of the
	// per-call enrich flag.
	EnrichEnabled bool
	// ConfirmDownloads asks the user to approve each file the download tool is
	// about to write to disk. LIBGEN_MCP_CONFIRM_DOWNLOADS, default true, and only
	// ever consulted when the client advertised elicitation — a client that cannot
	// be asked is never prompted whatever this says. Set it false to save without
	// prompting, the deployment-wide form of the download tool's
	// skip_confirmation argument and of the prompt's own "stop asking" checkbox.
	ConfirmDownloads bool
	// RetryEverySource gives every download source the full start-retry schedule
	// instead of only the last one that can serve an item.
	// LIBGEN_MCP_DOWNLOAD_RETRY_EVERY_SOURCE, a bool, default false.
	//
	// The default is the restrained one: a source with another behind it gets a
	// single attempt, so a source that is down does not hold up one that is not.
	// It is phrased as an opt-in to the old behavior rather than an opt-out of the
	// new one, so that a Config built by hand — a test, or an embedder — gets the
	// better behavior from its zero value instead of the worse one.
	RetryEverySource bool
	// ExtraSources is the deployment default for when the extra searchers (Anna's
	// Archive plus the open-access providers) are consulted. LIBGEN_MCP_EXTRA_SOURCES,
	// default auto.
	ExtraSources ExtraSourcesMode
	// AllowPrivateAddresses lifts the block on connecting to loopback, link-local,
	// private and carrier-grade-NAT addresses. LIBGEN_MCP_ALLOW_PRIVATE_ADDRESSES, a
	// bool, default FALSE.
	//
	// The block exists because almost every URL this server fetches was supplied by
	// a third party — a publisher's link deposited with Crossref, a repository's
	// download URL republished by an open-access index, a citation_pdf_url scraped
	// off a page — so without it, anyone able to place a URL in one of those indexes
	// can aim this server at the operator's LAN or at a cloud instance-metadata
	// endpoint (see internal/netguard).
	//
	// The one legitimate reason to set it is an operator running their own mirror on
	// their own network and pointing LIBGEN_MIRROR at it. Setting it re-opens the
	// whole class for every source at once, which is why it is off by default and
	// says so in its name.
	AllowPrivateAddresses bool
	// Telemetry turns OpenTelemetry on. LIBGEN_MCP_TELEMETRY, a bool, default
	// FALSE.
	//
	// Off unless an operator asks, for privacy rather than for cost:
	// instrumenting a deployment is a decision about that deployment's own
	// users, and a server that traced by default would be making it for them.
	// Everything else about the exporters — endpoint, headers, timeouts,
	// sampling, resource attributes — is read from the standard OTEL_* variables
	// by the SDK itself, which is why this is the only name here.
	//
	// It is a variable and not a flag on purpose: flags on this server belong to
	// the transport, and a second spelling would be a precedence to explain for
	// no gain.
	Telemetry bool
	// TelemetrySignals selects which signals are exported, as a comma-separated
	// subset of traces, metrics and logs. LIBGEN_MCP_TELEMETRY_SIGNALS, empty
	// (all three) by default.
	//
	// Separable because their costs differ: traces are per call, metrics are
	// aggregated, and logs duplicate a stream an operator shipping stderr to a
	// pipeline is already collecting.
	TelemetrySignals string
	// TelemetryIdentity selects what an exported signal may say about who made a
	// call: none, pseudonymous or full. LIBGEN_MCP_TELEMETRY_IDENTITY, default
	// none.
	//
	// It is kept as the operator's string rather than a parsed value because
	// this package must not depend on internal/telemetry: the validation lives
	// where the policy does, and an unknown value fails startup there.
	TelemetryIdentity string
	// TelemetryIdentityKey is the operator's pseudonymisation secret.
	// LIBGEN_MCP_TELEMETRY_IDENTITY_KEY, empty by default.
	//
	// Supplied, it gives every replica the same digest for one caller, and it
	// never rotates: a key the operator provided is theirs to rotate, on their
	// schedule, from outside. Empty, a key is generated at startup and written
	// nowhere, so the pseudonym dies with the process.
	//
	// It is a credential and has no flag, for the reason the other three do not:
	// a secret on a command line is visible to every user on the machine through
	// ps and lands in shell history.
	TelemetryIdentityKey string
	// TelemetryIdentityRotation is how long a *generated* identity key lives.
	// LIBGEN_MCP_TELEMETRY_IDENTITY_ROTATION, zero (the life of the process) by
	// default, capped at thirty days.
	//
	// Ignored when a key is configured, with a warning: rotating a key somebody
	// else supplied would destroy the correlation they configured it for.
	TelemetryIdentityRotation time.Duration
	// AllowedReadDirs widens the directories the read tool's `path` argument may
	// resolve into. LIBGEN_MCP_ALLOWED_READ_DIRS, an OS path list (colon-separated
	// on Unix, semicolon-separated on Windows). Empty by default.
	//
	// Without it, a caller-supplied path must resolve under the working directory,
	// the OS temp directory or LIBGEN_MCP_DOWNLOAD_DIR. That is deliberately narrow:
	// the text read returns is labeled UNTRUSTED, so a model acting on an
	// instruction embedded in one document can ask for another, and without a
	// containment ~/.ssh/id_rsa is a file like any other.
	//
	// It is a widening rather than a switch because a containment nobody can widen
	// on purpose gets switched off by whoever hits it.
	AllowedReadDirs []string
	// AllowedDownloadDirs is the same for the download tool's `path` argument, which
	// is a destination this server writes to rather than a file it reads.
	// LIBGEN_MCP_ALLOWED_DOWNLOAD_DIRS, an OS path list. Empty by default.
	//
	// Separate from AllowedReadDirs on purpose: what a deployment is willing to
	// have read and what it is willing to have written are different decisions, and
	// an operator who widened one has not widened the other.
	AllowedDownloadDirs []string
}

// ExtraSourcesMode selects when the extra searchers (Anna's Archive plus the
// open-access providers) are consulted. The behavior is three-valued, so it is an
// enum rather than a bool: "always" and "never" are each different from the
// default and from each other.
type ExtraSourcesMode string

const (
	// ExtraSourcesAuto consults the extra searchers only when the Library Genesis
	// catalog returns nothing or fails. It is the default.
	ExtraSourcesAuto ExtraSourcesMode = "auto"
	// ExtraSourcesAlways consults them on every search, concurrently with the catalog.
	ExtraSourcesAlways ExtraSourcesMode = "always"
	// ExtraSourcesNever restricts every search to the catalog, even on a miss. It
	// exists for policy: a deployment may have reasons not to contact the extra
	// providers at all.
	ExtraSourcesNever ExtraSourcesMode = "never"
)

// ParseExtraSourcesMode converts an environment value to a mode, rejecting anything
// unrecognized so a typo fails at startup instead of silently changing behavior.
func ParseExtraSourcesMode(v string) (ExtraSourcesMode, error) {
	switch ExtraSourcesMode(strings.ToLower(strings.TrimSpace(v))) {
	case ExtraSourcesAuto:
		return ExtraSourcesAuto, nil
	case ExtraSourcesAlways:
		return ExtraSourcesAlways, nil
	case ExtraSourcesNever:
		return ExtraSourcesNever, nil
	default:
		// The caller names the surface: the same parse serves the environment
		// variable and the per-call argument, and telling a model its search
		// argument was an environment variable sends it looking in the wrong place.
		return "", fmt.Errorf("unknown extra-sources mode %q (allowed: auto, always, never)", v)
	}
}

// defaultStartRetryWaits returns the built-in start-retry schedule: three waits
// of 5s, then three of 10s, then one of 15s — eight attempts spread over ~60s
// before a source is considered unable to start.
func defaultStartRetryWaits() []time.Duration {
	return []time.Duration{
		5 * time.Second, 5 * time.Second, 5 * time.Second,
		10 * time.Second, 10 * time.Second, 10 * time.Second,
		15 * time.Second,
	}
}

// KnownSources lists the download-source names recognized by LIBGEN_MCP_SOURCES,
// in their natural chain order (DOI-based first, then md5-based). It is the
// authority both for validating the configured list and for building the chain.
//
// The legal open-access providers lead: unpaywall, then OpenAlex, Europe PMC,
// bioRxiv/medRxiv, the publisher-direct group (the RFC Editor, NIST, Schloss
// Dagstuhl, the ACL Anthology, Zenodo, SciELO Brazil and the FAO), Internet Archive
// Scholar (fatcat) and CORE for articles, then OAPEN and the Internet Archive for
// books. The publisher-direct sources each claim only their own DOI registrant
// prefix — 10.17487, 10.6028, 10.4230, 10.18653/10.3115, 10.5281/zenodo, 10.1590 and
// 10.4060 respectively — so they resolve their own documents authoritatively and are
// invisible to every other identifier. crossref closes that group: it fetches the
// full-text link the publisher itself deposited, for any DOI, and is the LAST of the
// article-specific resolvers because a link deposited with Crossref states a
// syndication contract rather than a right to read — the major publishers refuse it
// to an anonymous client — so it is the least likely of them to produce bytes. After
// it come the two book sources, OAPEN and the Internet Archive, which an article DOI
// reaches only where the work is a monograph. Only then come the shadow libraries — scihub and scidb for articles, libgen,
// randombook and annas for md5-keyed books — so a freely licensed copy is always
// preferred when one exists.
//
// Ordering only matters between sources that claim the same item, so the single
// list yields the right per-identifier chain: an ISBN tries oapen then archive; a
// DOI tries the article providers, then oapen (which also holds monograph DOIs),
// then Sci-Hub; an md5 tries libgen, randombook and annas as before. scielo is the
// one publisher-direct source whose prefix another keyless source also reaches —
// fatcat preserves part of the SciELO corpus — and it precedes fatcat deliberately,
// so the publisher's own current copy is preferred over an archive capture that lags
// publication.
//
// openalex follows unpaywall rather than leading because the two read the same
// open-access index: where a contact email is configured, Unpaywall's own answer
// is the authoritative one. openalex needs no credential at all, so it is what
// covers that ground on a default keyless deployment, where unpaywall declines to
// run.
var KnownSources = []string{
	"unpaywall", "openalex", "europepmc", "biorxiv", "rfc", "nist", "dagstuhl", "acl",
	"zenodo", "scielo", "fao", "fatcat", "core", "crossref", "oapen", "archive",
	"scihub", "scidb", "libgen", "randombook", "annas",
}

// DefaultActionTimeout bounds one tool call's handler.
//
// There is no derivation from a protocol here, so this is a judgement, and the
// numbers it is judged against are this server's own. The longest a legitimate
// call can spend before a byte moves is the start-retry schedule (about 60s of
// waits) plus one resolve budget per source it tries — twenty-one sources at
// 30s is about ten and a half minutes, so roughly twelve minutes of resolving
// before a download that is going to work has begun. After that the stall guard
// is the only bound, and it is not a wall clock: a mirror delivering one byte
// every fifty-nine seconds runs forever.
//
// Hosts that take the request and never answer cost one stall window per attempt
// on top. With every source in front silent and the last one silent until its
// final retry, that is twenty-eight attempts at 30s of resolving and 60s of
// waiting, plus the schedule: about forty-three minutes, still inside the hour.
//
// An hour is over five times the worst legitimate resolve, so no call that was
// going to succeed reaches it, and it is sixty stall windows, so a trickle is
// bounded. TestDefaultActionTimeoutExceedsTheBoundsBeneathIt pins these
// inequalities, because a later change to the retry schedule or the resolve
// budget could otherwise make this cap the binding constraint without anybody
// noticing.
//
// Expect to revise it once there is a measurement of what a large download
// actually costs on the hosted deployment. Until then it is deliberately
// generous: the failure it prevents is a held slot, and the failure it would
// cause if set too low is a refused download that would have worked.
const DefaultActionTimeout = time.Hour

// MaxActionTimeout is the ceiling the cap itself may be raised to. It refuses a
// typo — a value in the wrong unit is the shape to catch — rather than bounding
// anything a deployment would legitimately want.
const MaxActionTimeout = 24 * time.Hour

// defaultStdioMaxLineBytes is the inbound line ceiling on stdio when nothing
// configures one.
//
// Deliberately above the largest legitimate message rather than below it, and
// deliberately the same number an HTTP deployment refuses at with
// --max-request-body-bytes left at 0 — the SDK's own 4 MiB — so a message
// accepted on one transport is not refused on the other.
const defaultStdioMaxLineBytes = 4 << 20

// maxStdioMaxLineBytes is the ceiling the ceiling itself may be raised to.
//
// It is the SDK's own line default, which is the most the transport underneath
// will buffer: a larger value here would be a number the filter honors and the
// SDK does not, so a message between the two would pass one and be cut off by
// the other.
const maxStdioMaxLineBytes = 16 << 20

// defaultScihubHosts is the ordered list of Sci-Hub mirror hosts tried when
// LIBGEN_MCP_SCIHUB_HOSTS is unset. Mirrors rotate, so the source falls through
// the list until one serves an article page.
var defaultScihubHosts = []string{"sci-hub.ee", "sci-hub.se", "sci-hub.st", "sci-hub.ru", "sci-hub.wf"}

// Defaults returns the configuration that every LIBGEN_MCP_* variable falls
// back to when it is unset. Load starts from this and applies the environment
// on top.
//
// It is exported so a test needing a realistic config can start from the real
// defaults instead of a struct literal. A literal silently opts out of every
// default added afterwards: ConfirmDownloads arrived defaulting to true, the
// end-to-end helper's literal left it at the zero value, and the
// download-confirmation tests began asserting a prompt their own config had
// switched off.
//
// DownloadDir is not set here — it resolves against the user's home directory,
// which is Load's job and an error path this cannot express.
func Defaults() *Config {
	return &Config{
		Timeout:                 10 * time.Second,
		MirrorProbeInterval:     10 * time.Minute,
		ResolveBudget:           30 * time.Second,
		LogLevel:                slog.LevelInfo,
		RateRPS:                 1,
		RateBurst:               1,
		MaxDownloadBytes:        0,
		MaxConcurrentDownloads:  2,
		RetryAttempts:           3,
		UnpaywallEmail:          "", // empty disables the unpaywall source; each deployment sets its own contact email via LIBGEN_MCP_UNPAYWALL_EMAIL
		ScihubHosts:             append([]string(nil), defaultScihubHosts...),
		DownloadStartRetryWaits: defaultStartRetryWaits(),
		DownloadStallTimeout:    60 * time.Second,
		ReadMaxChars:            6000,
		ReadDefaultPages:        5,
		ReadCacheBytes:          512 << 20, // 512 MiB
		StdioMaxLineBytes:       defaultStdioMaxLineBytes,
		ActionTimeout:           DefaultActionTimeout,
		ReadCacheTTL:            10 * time.Minute,
		EnrichEnabled:           true,
		ConfirmDownloads:        true,
		ExtraSources:            ExtraSourcesAuto,
	}
}

// Load builds the configuration from environment variables, starting from
// Defaults.
//
// Every new variable is optional; an empty string uses the default value. A
// numeric value that is present but invalid produces an error instead of
// silently falling back to the default.
//
// The dotenv files this server reads are loaded first, and the order is the
// whole of their precedence: godotenv never overwrites a variable that is
// already set, so the process environment the MCP client passed wins over the
// file LIBGEN_MCP_ENV_FILE names, which wins over ~/.libgen-mcp.env. A .env in
// the working directory is on no part of that list; see env_file.go for why.
func Load() (*Config, error) {
	LoadEnvFiles()
	cfg := Defaults()
	// LIBGEN_MIRROR is read bare on purpose and is the one variable that does
	// not go through Getenv: it is the mirror family's own convention, not a
	// name this server invented. See EnvPrefix.
	cfg.Mirror = strings.TrimRight(os.Getenv("LIBGEN_MIRROR"), "/")
	loadStringVars(cfg)
	if dir := Getenv("DOWNLOAD_DIR"); dir != "" {
		cfg.DownloadDir = dir
	} else {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("resolving home dir: %w", err)
		}
		cfg.DownloadDir = filepath.Join(home, "Downloads")
	}
	if v := Getenv("TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", EnvName("TIMEOUT"), err)
		}
		cfg.Timeout = d
	}
	if v := Getenv("LOG_LEVEL"); v != "" {
		level, err := logging.ParseLevel(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", EnvName("LOG_LEVEL"), err)
		}
		cfg.LogLevel = level
	}
	if err := loadDownloadTuning(cfg); err != nil {
		return nil, err
	}
	if err := loadNumeric(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// loadStringVars applies the simple string-based environment overrides that need
// no validation. Extracted from Load to keep its cognitive complexity in check.
func loadStringVars(cfg *Config) {
	if v := Getenv("UNPAYWALL_EMAIL"); v != "" {
		cfg.UnpaywallEmail = v
	}
	if v := Getenv("ANNAS_KEY"); v != "" {
		cfg.AnnasKey = v
	}
	if v := Getenv("CORE_KEY"); v != "" {
		cfg.CoreKey = v
	}
	if v := TrimmedGetenv("OPENALEX_KEY"); v != "" {
		cfg.OpenAlexKey = v
	}
	if v := Getenv("SCIHUB_HOSTS"); v != "" {
		cfg.ScihubHosts = splitHosts(v)
	}
	if v := Getenv("SOURCES"); v != "" {
		cfg.Sources = splitHosts(v)
	}
	// filepath.SplitList rather than a comma split: these are paths, and a path
	// list is spelled the way the platform spells one — colons on Unix,
	// semicolons on Windows — because a Windows path contains a colon of its own.
	if v := Getenv("ALLOWED_READ_DIRS"); v != "" {
		cfg.AllowedReadDirs = filepath.SplitList(v)
	}
	if v := Getenv("ALLOWED_DOWNLOAD_DIRS"); v != "" {
		cfg.AllowedDownloadDirs = filepath.SplitList(v)
	}
	if v := TrimmedGetenv("TELEMETRY_SIGNALS"); v != "" {
		cfg.TelemetrySignals = v
	}
	if v := TrimmedGetenv("TELEMETRY_IDENTITY"); v != "" {
		cfg.TelemetryIdentity = v
	}
	// Not trimmed: a secret is whatever the operator set, and silently altering
	// one would give two deployments that believe they share a key two different
	// digests.
	if v := Getenv("TELEMETRY_IDENTITY_KEY"); v != "" {
		cfg.TelemetryIdentityKey = v
	}
}

// loadDownloadTuning fills the download-tuning fields (the per-source resolve
// budget, the stall timeout and the start-retry schedule) from the environment,
// leaving the spec defaults in place when the variables are unset.
func loadDownloadTuning(cfg *Config) error {
	if v := Getenv("RESOLVE_BUDGET"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("%s: %w", EnvName("RESOLVE_BUDGET"), err)
		}
		cfg.ResolveBudget = d
	}
	if v := Getenv("DOWNLOAD_STALL_TIMEOUT"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("%s: %w", EnvName("DOWNLOAD_STALL_TIMEOUT"), err)
		}
		cfg.DownloadStallTimeout = d
	}
	if v := Getenv("DOWNLOAD_START_RETRY_WAITS"); v != "" {
		waits, err := parseDurations(v)
		if err != nil {
			return fmt.Errorf("%s: %w", EnvName("DOWNLOAD_START_RETRY_WAITS"), err)
		}
		cfg.DownloadStartRetryWaits = waits
	}
	return nil
}

// parseDurations parses a comma-separated list of Go durations (e.g.
// "5s,5s,10s"), trimming whitespace and dropping empty entries. An unparseable
// entry is an error so a malformed schedule fails fast rather than being
// silently ignored.
func parseDurations(v string) ([]time.Duration, error) {
	parts := strings.Split(v, ",")
	waits := make([]time.Duration, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		d, err := time.ParseDuration(p)
		if err != nil {
			return nil, fmt.Errorf("invalid duration %q: %w", p, err)
		}
		waits = append(waits, d)
	}
	return waits, nil
}

// loadBools fills the boolean scalar fields of cfg from the environment. It is
// split out of loadNumeric so neither grows past the cognitive-complexity budget
// as flags are added: each variable costs one more branch, and this file is where
// every new LIBGEN_MCP_* setting lands.
func loadBools(cfg *Config) error {
	for _, b := range []struct {
		key string
		dst *bool
	}{
		{"REMOTE_DOWNLOADS", &cfg.RemoteDownloads},
		{"ENRICH", &cfg.EnrichEnabled},
		{"CONFIRM_DOWNLOADS", &cfg.ConfirmDownloads},
		{"DOWNLOAD_RETRY_EVERY_SOURCE", &cfg.RetryEverySource},
		{"ALLOW_PRIVATE_ADDRESSES", &cfg.AllowPrivateAddresses},
		{"TELEMETRY", &cfg.Telemetry},
	} {
		if err := envBool(b.key, b.dst); err != nil {
			return err
		}
	}
	// SERVER_FETCH is the one boolean loaded as a tri-state, because its default
	// is not a constant: it depends on the transport, which config cannot see.
	return envBoolPtr("SERVER_FETCH", &cfg.ServerFetch)
}

// loadNumeric fills the numeric and boolean scalar fields of cfg from the
// environment.
func loadNumeric(cfg *Config) error {
	if err := loadBools(cfg); err != nil {
		return err
	}
	if v := Getenv("EXTRA_SOURCES"); v != "" {
		mode, err := ParseExtraSourcesMode(v)
		if err != nil {
			// Startup names the variable; the parser cannot, because the same parse
			// also serves the per-call search argument.
			return fmt.Errorf("%s: %w", EnvName("EXTRA_SOURCES"), err)
		}
		cfg.ExtraSources = mode
	}
	if err := envFloat("RATE_RPS", &cfg.RateRPS); err != nil {
		return err
	}
	if err := envInt("RATE_BURST", &cfg.RateBurst); err != nil {
		return err
	}
	if err := envInt64("MAX_DOWNLOAD_BYTES", &cfg.MaxDownloadBytes); err != nil {
		return err
	}
	if err := envInt("MAX_CONCURRENT_DOWNLOADS", &cfg.MaxConcurrentDownloads); err != nil {
		return err
	}
	if err := envInt("RETRY_ATTEMPTS", &cfg.RetryAttempts); err != nil {
		return err
	}
	if err := envInt("READ_MAX_CHARS", &cfg.ReadMaxChars); err != nil {
		return err
	}
	if err := envInt("READ_DEFAULT_PAGES", &cfg.ReadDefaultPages); err != nil {
		return err
	}
	if err := envInt64("READ_CACHE_BYTES", &cfg.ReadCacheBytes); err != nil {
		return err
	}
	if err := envInt("STDIO_MAX_LINE_BYTES", &cfg.StdioMaxLineBytes); err != nil {
		return err
	}
	if err := envDuration("ACTION_TIMEOUT", &cfg.ActionTimeout); err != nil {
		return err
	}
	if err := envDuration("MIRROR_PROBE_INTERVAL", &cfg.MirrorProbeInterval); err != nil {
		return err
	}
	if err := envDuration("READ_CACHE_TTL", &cfg.ReadCacheTTL); err != nil {
		return err
	}
	if err := envDuration("TELEMETRY_IDENTITY_ROTATION", &cfg.TelemetryIdentityRotation); err != nil {
		return err
	}
	return nil
}

// splitHosts parses a comma-separated host list, trimming surrounding whitespace
// from each entry and dropping empties, so "a , b ," yields ["a", "b"].
func splitHosts(v string) []string {
	parts := strings.Split(v, ",")
	hosts := make([]string, 0, len(parts))
	for _, p := range parts {
		if h := strings.TrimSpace(p); h != "" {
			hosts = append(hosts, h)
		}
	}
	return hosts
}

// The six helpers below all take the SHORT name of a setting and read it through
// [Getenv], which applies [EnvPrefix]. They report a bad value against the full
// name, because that is what an operator has in their environment.
//
// Every one of them treats an unparseable value as an error rather than a
// warning, which is stricter than merely noticing it: a variable that is set but
// unreadable is a deployment that does not do what its configuration says, and
// falling back to the default in silence is how that survives to production.

// envBool overwrites *dst with the boolean read from the variable name if
// present. It accepts the forms strconv.ParseBool understands (1/0, t/f,
// true/false).
//
// That house grammar covers every LIBGEN_MCP_* boolean, including any telemetry
// switch. It is deliberately looser than the OpenTelemetry specification's,
// which accepts "true" alone: an operator typing 1 is right everywhere else on
// this configuration surface, and being right here too is worth more than
// agreeing with a specification that governs the OTEL_* names rather than ours.
// A specification-grammar variable is parsed where it is read, not here.
func envBool(name string, dst *bool) error {
	v := Getenv(name)
	if v == "" {
		return nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return fmt.Errorf("%s: %w", EnvName(name), err)
	}
	*dst = b
	return nil
}

// envBoolPtr fills *dst with the boolean read from the variable key if present,
// leaving it nil when the variable is unset or empty. It is envBool's tri-state
// twin, for a setting whose default is decided later rather than by the zero
// value: nil is "the operator said nothing", which an explicit false does not
// mean. An unparseable value is an error, the same as envBool's.
func envBoolPtr(name string, dst **bool) error {
	v := Getenv(name)
	if v == "" {
		return nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return fmt.Errorf("%s: %w", EnvName(name), err)
	}
	*dst = &b
	return nil
}

// envInt overwrites *dst with the integer read from the variable name if present.
func envInt(name string, dst *int) error {
	v := Getenv(name)
	if v == "" {
		return nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fmt.Errorf("%s: %w", EnvName(name), err)
	}
	*dst = n
	return nil
}

// envInt64 overwrites *dst with the int64 read from the variable name if present.
func envInt64(name string, dst *int64) error {
	v := Getenv(name)
	if v == "" {
		return nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return fmt.Errorf("%s: %w", EnvName(name), err)
	}
	*dst = n
	return nil
}

// envFloat overwrites *dst with the float64 read from the variable name if present.
func envFloat(name string, dst *float64) error {
	v := Getenv(name)
	if v == "" {
		return nil
	}
	n, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return fmt.Errorf("%s: %w", EnvName(name), err)
	}
	*dst = n
	return nil
}

// envDuration overwrites *dst with the Go duration read from the variable name
// if present.
func envDuration(name string, dst *time.Duration) error {
	v := Getenv(name)
	if v == "" {
		return nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return fmt.Errorf("%s: %w", EnvName(name), err)
	}
	*dst = d
	return nil
}

// Validate checks that the configuration values are within range and that the
// mirror and download directory are usable.
func (c *Config) Validate() error {
	if err := c.validateRanges(); err != nil {
		return err
	}
	if err := c.validateReadRanges(); err != nil {
		return err
	}
	if err := c.validateDownloadTuning(); err != nil {
		return err
	}
	if err := validateUnpaywallEmail(c.UnpaywallEmail); err != nil {
		return err
	}
	if err := validateScihubHosts(c.ScihubHosts); err != nil {
		return err
	}
	if err := validateSources(c.Sources); err != nil {
		return err
	}
	if err := validateMirror(c.Mirror); err != nil {
		return err
	}
	return validateDownloadDir(c.DownloadDir)
}

// validateRanges checks that the numeric configuration fields fall within their
// allowed bounds, reporting the first out-of-range field in declaration order.
func (c *Config) validateRanges() error {
	if c.RateRPS <= 0 || c.RateRPS > 20 {
		return fmt.Errorf("LIBGEN_MCP_RATE_RPS must be in (0, 20], got %v", c.RateRPS)
	}
	if c.RateBurst < 1 || c.RateBurst > 100 {
		return fmt.Errorf("LIBGEN_MCP_RATE_BURST must be in [1, 100], got %d", c.RateBurst)
	}
	if c.MaxDownloadBytes < 0 || c.MaxDownloadBytes > maxDownloadBytesLimit {
		return fmt.Errorf("LIBGEN_MCP_MAX_DOWNLOAD_BYTES must be in [0, %d], got %d", maxDownloadBytesLimit, c.MaxDownloadBytes)
	}
	if c.MaxConcurrentDownloads < 1 || c.MaxConcurrentDownloads > 16 {
		return fmt.Errorf("LIBGEN_MCP_MAX_CONCURRENT_DOWNLOADS must be in [1, 16], got %d", c.MaxConcurrentDownloads)
	}
	if c.RetryAttempts < 1 || c.RetryAttempts > 10 {
		return fmt.Errorf("LIBGEN_MCP_RETRY_ATTEMPTS must be in [1, 10], got %d", c.RetryAttempts)
	}
	if c.Timeout <= 0 || c.Timeout > maxTimeout {
		return fmt.Errorf("LIBGEN_MCP_TIMEOUT must be in (0, %v], got %v", maxTimeout, c.Timeout)
	}
	if c.MirrorProbeInterval < 0 || c.MirrorProbeInterval > maxMirrorProbeInterval {
		return fmt.Errorf("LIBGEN_MCP_MIRROR_PROBE_INTERVAL must be 0 (disabled) or in (0, %v], got %v", maxMirrorProbeInterval, c.MirrorProbeInterval)
	}
	return c.validateProcessLimits()
}

// validateProcessLimits checks the two bounds that are about what one call may
// cost this PROCESS rather than about the shape of a request: how large a
// message it will assemble, and how long it will spend on one call.
//
// Separate from validateRanges because they answer a different question and are
// refused for different reasons — and because both are refused at startup rather
// than at the first message or the first slow download, where the symptom would
// be indistinguishable from an upstream being unhelpful.
func (c *Config) validateProcessLimits() error {
	// Refused rather than clamped: a deployment whose client sends 8 MiB
	// messages and whose operator typed 80000000 has a server that will cut
	// every one of them off, and the only sign is a client reporting a refusal
	// it cannot explain.
	if c.StdioMaxLineBytes < 1 || c.StdioMaxLineBytes > maxStdioMaxLineBytes {
		return fmt.Errorf("LIBGEN_MCP_STDIO_MAX_LINE_BYTES must be in [1, %d], got %d", maxStdioMaxLineBytes, c.StdioMaxLineBytes)
	}
	// Zero is a value rather than an omission here: it turns the cap off, which
	// is a deployment saying it would rather hold a slot than refuse a download.
	// Negative is a typo, and anything past a day is a unit mistake.
	if c.ActionTimeout < 0 || c.ActionTimeout > MaxActionTimeout {
		return fmt.Errorf("LIBGEN_MCP_ACTION_TIMEOUT must be in [0, %v] (0 disables it), got %v", MaxActionTimeout, c.ActionTimeout)
	}
	return nil
}

// validateReadRanges checks that the read-tool and temp-cache tuning fields
// (ReadMaxChars, ReadDefaultPages, ReadCacheBytes, ReadCacheTTL) fall within
// their allowed bounds, reporting the first out-of-range field in declaration
// order.
func (c *Config) validateReadRanges() error {
	if c.ReadMaxChars < 500 || c.ReadMaxChars > 200000 {
		return fmt.Errorf("LIBGEN_MCP_READ_MAX_CHARS must be in [500, 200000], got %d", c.ReadMaxChars)
	}
	if c.ReadDefaultPages < 1 || c.ReadDefaultPages > 200 {
		return fmt.Errorf("LIBGEN_MCP_READ_DEFAULT_PAGES must be in [1, 200], got %d", c.ReadDefaultPages)
	}
	if c.ReadCacheBytes < 1<<20 || c.ReadCacheBytes > maxDownloadBytesLimit {
		return fmt.Errorf("LIBGEN_MCP_READ_CACHE_BYTES must be in [%d, %d], got %d", int64(1<<20), maxDownloadBytesLimit, c.ReadCacheBytes)
	}
	if c.ReadCacheTTL < time.Second || c.ReadCacheTTL > 24*time.Hour {
		return fmt.Errorf("LIBGEN_MCP_READ_CACHE_TTL must be in [%v, %v], got %v", time.Second, 24*time.Hour, c.ReadCacheTTL)
	}
	return nil
}

// validateDownloadTuning checks the resolve budget, the start-retry schedule and
// the stall timeout: the resolve budget and the stall window must each be
// positive and within their ceiling, the schedule must not list more than
// maxStartRetries waits, and each wait must be positive and within its ceiling.
func (c *Config) validateDownloadTuning() error {
	if c.ResolveBudget <= 0 || c.ResolveBudget > maxResolveBudget {
		return fmt.Errorf("LIBGEN_MCP_RESOLVE_BUDGET must be in (0, %v], got %v", maxResolveBudget, c.ResolveBudget)
	}
	if c.DownloadStallTimeout <= 0 || c.DownloadStallTimeout > maxStallTimeout {
		return fmt.Errorf("LIBGEN_MCP_DOWNLOAD_STALL_TIMEOUT must be in (0, %v], got %v", maxStallTimeout, c.DownloadStallTimeout)
	}
	if len(c.DownloadStartRetryWaits) > maxStartRetries {
		return fmt.Errorf("LIBGEN_MCP_DOWNLOAD_START_RETRY_WAITS must list at most %d waits, got %d", maxStartRetries, len(c.DownloadStartRetryWaits))
	}
	for _, w := range c.DownloadStartRetryWaits {
		if w <= 0 || w > maxStartRetryWait {
			return fmt.Errorf("LIBGEN_MCP_DOWNLOAD_START_RETRY_WAITS entries must be in (0, %v], got %v", maxStartRetryWait, w)
		}
	}
	return nil
}

// validateUnpaywallEmail applies a basic sanity check to the Unpaywall contact
// address. An empty value is valid and disables the unpaywall source (each
// deployment opts in by setting its own email); a non-empty value must contain
// an "@" and have a "." somewhere after it (the Unpaywall API rejects requests
// without a plausible email).
//
// It must also hold no parenthesis. The address travels in a User-Agent as
// " (mailto:address)", and netguard removes that comment when a redirect leaves
// the origin it was set for. An address carrying ")" would end the comment early
// and leave the rest of itself behind on the next host, and one carrying "(" can
// open a comment the strip does not recognize. No address a person uses needs
// either, so a value with one is refused rather than escaped.
func validateUnpaywallEmail(email string) error {
	if email == "" {
		return nil
	}
	if strings.ContainsAny(email, "()") {
		return fmt.Errorf("LIBGEN_MCP_UNPAYWALL_EMAIL must not contain a parenthesis, got %q", email)
	}
	at := strings.Index(email, "@")
	if at <= 0 {
		return fmt.Errorf("LIBGEN_MCP_UNPAYWALL_EMAIL must contain %q, got %q", "@", email)
	}
	dot := strings.Index(email[at+1:], ".")
	if dot <= 0 || at+1+dot == len(email)-1 {
		return fmt.Errorf("LIBGEN_MCP_UNPAYWALL_EMAIL must have a domain with a dot, got %q", email)
	}
	return nil
}

// validateScihubHosts checks that the Sci-Hub host list is non-empty and that
// each entry is a bare host: no scheme and no slash (the source builds
// https://<host>/<doi> itself, so a scheme or path here would corrupt the URL).
func validateScihubHosts(hosts []string) error {
	if len(hosts) == 0 {
		return errors.New("LIBGEN_MCP_SCIHUB_HOSTS must list at least one host")
	}
	for _, h := range hosts {
		if h == "" {
			return errors.New("LIBGEN_MCP_SCIHUB_HOSTS must not contain empty hosts")
		}
		if strings.Contains(h, "/") || strings.Contains(h, "://") {
			return fmt.Errorf("LIBGEN_MCP_SCIHUB_HOSTS entries must be bare hosts, got %q", h)
		}
	}
	return nil
}

// validateSources checks that every entry in the enabled-sources list names a
// known download source (case-insensitive). An empty list is valid and means
// "all sources enabled".
func validateSources(sources []string) error {
	for _, s := range sources {
		if !slices.Contains(KnownSources, strings.ToLower(strings.TrimSpace(s))) {
			return fmt.Errorf("LIBGEN_MCP_SOURCES has unknown source %q (allowed: %s)", s, strings.Join(KnownSources, ", "))
		}
	}
	return nil
}

// ResolveServerFetch settles the LIBGEN_MCP_SERVER_FETCH tri-state against the
// transport and records the answer on the Config, so the tool registration and
// the libgen client both read one decided value instead of re-deriving it from a
// transport neither of them can see. It returns that value.
//
// Unset defaults to off for a remote deployment and on for a local stdio one,
// because the two differ in whose internet connection and whose disk a fetch
// consumes. A hosted server pulls a file over an egress IP shared by every user
// it serves, so one caller's multi-megabyte transfers can get the address
// throttled or blocked and take the deployment down for everybody; the client
// fetching the link instead confines that cost to whoever caused it. On a local
// stdio server the connection and the disk are the user's own, and fetching the
// file is precisely what they asked for.
//
// An explicit value wins in both directions: an operator who has the egress
// capacity can turn fetching on for a hosted deployment, and one running locally
// can turn it off.
//
// "Explicit" includes a line in ~/.libgen-mcp.env, and that is worth saying out
// loud because of what it decides: this value determines whether the read tool
// is registered at all. A home file turning fetching off makes a local server
// serve three tools instead of four, which a client reports as a tool that
// vanished rather than as a setting that changed. The dotenv loader announces
// the file it read at startup for exactly this class of surprise; see
// env_file.go.
func (c *Config) ResolveServerFetch(remote bool) bool {
	if c.ServerFetch == nil {
		allowed := !remote
		c.ServerFetch = &allowed
	}
	return *c.ServerFetch
}

// ServerFetchAllowed reports whether this deployment may pull a file's body. An
// unresolved tri-state reads as allowed: every Config built directly rather than
// through the server's startup — tests, the documentation generators — is local
// by construction, which is the case ResolveServerFetch also defaults to on.
func (c *Config) ServerFetchAllowed() bool {
	return c.ServerFetch == nil || *c.ServerFetch
}

// SourceEnabled reports whether the named download source should be part of the
// chain. When Sources is empty every source is enabled; otherwise only the listed
// names (compared case-insensitively) are. Two sources are additionally gated on a
// credential: unpaywall on a configured contact email (its API rejects requests
// without one, so an empty LIBGEN_MCP_UNPAYWALL_EMAIL disables it), and core on a
// configured API key (an empty LIBGEN_MCP_CORE_KEY leaves the source out of the
// chain), regardless of the Sources list.
func (c *Config) SourceEnabled(name string) bool {
	if strings.EqualFold(strings.TrimSpace(name), "unpaywall") && strings.TrimSpace(c.UnpaywallEmail) == "" {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(name), "core") && strings.TrimSpace(c.CoreKey) == "" {
		return false
	}
	if len(c.Sources) == 0 {
		return true
	}
	for _, s := range c.Sources {
		if strings.EqualFold(strings.TrimSpace(s), name) {
			return true
		}
	}
	return false
}

// OperatorHosts returns the destinations this deployment's operator named in
// its own configuration, as written: the forced mirror (LIBGEN_MIRROR) and the
// Sci-Hub hosts (LIBGEN_MCP_SCIHUB_HOSTS).
//
// internal/netguard is the consumer, and the distinction it draws is the reason
// this exists: a host the operator wrote down is theirs to choose, while a URL
// some third party deposited in an open-access index is not. Only configuration
// belongs here — a mirror hostname scraped from the shadowlibraries catalog, a
// provider's result and a resolved download URL are all third-party, however
// ordinary they look.
//
// The values are returned as configured, scheme and port included; normalizing
// them to bare hostnames is netguard's job, so the two cannot disagree about
// what a host is.
func (c *Config) OperatorHosts() []string {
	hosts := make([]string, 0, 1+len(c.ScihubHosts))
	if strings.TrimSpace(c.Mirror) != "" {
		hosts = append(hosts, c.Mirror)
	}
	return append(hosts, c.ScihubHosts...)
}

// validateMirror checks that a non-empty mirror is an http/https URL with a host.
func validateMirror(mirror string) error {
	if mirror == "" {
		return nil
	}
	u, err := url.Parse(mirror)
	if err != nil {
		return fmt.Errorf("LIBGEN_MIRROR is not a valid URL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("LIBGEN_MIRROR must use http or https, got scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return errors.New("LIBGEN_MIRROR must include a host")
	}
	return nil
}

// Test seams for the write-test cleanup steps. Closing a freshly created temp
// file and removing it from an already-verified-writable directory cannot fail
// deterministically on a real filesystem, so these are overridden in tests to
// exercise the defensive error branches below.
var (
	closeWriteTestFile  = (*os.File).Close
	removeWriteTestFile = os.Remove
)

// validateDownloadDir creates the download directory if missing and checks that
// it is writable using a temporary file.
func validateDownloadDir(dir string) error {
	if dir == "" {
		return errors.New("LIBGEN_MCP_DOWNLOAD_DIR must not be empty")
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("LIBGEN_MCP_DOWNLOAD_DIR %q is not usable: %w", dir, err)
	}
	f, err := os.CreateTemp(dir, ".libgen-mcp-write-test-*")
	if err != nil {
		return fmt.Errorf("LIBGEN_MCP_DOWNLOAD_DIR %q is not writable: %w", dir, err)
	}
	name := f.Name()
	if closeErr := closeWriteTestFile(f); closeErr != nil {
		return fmt.Errorf("LIBGEN_MCP_DOWNLOAD_DIR %q write test: %w", dir, closeErr)
	}
	if rmErr := removeWriteTestFile(name); rmErr != nil {
		return fmt.Errorf("LIBGEN_MCP_DOWNLOAD_DIR %q write test cleanup: %w", dir, rmErr)
	}
	return nil
}
