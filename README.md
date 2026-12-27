# helpers

Shared Go helpers in one module: `github.com/open-rails/helpers`. Requires Go 1.26.6 or newer. MigrateKit remains a separate module.

| Import | Purpose | Runtime dependencies |
| --- | --- | --- |
| `github.com/open-rails/helpers/api` | HTTP errors, responses, safe metadata and pagination | Standard library |
| `github.com/open-rails/helpers/smtp` | Send email through any SMTP server (`smtptest`: an in-process server for end-to-end tests) | Standard library |
| `github.com/open-rails/helpers/message` | One message contract for every library that tells a person something; direct senders `message/email` (SMTP) and `message/twilio` (SMS) | Standard library |
| `github.com/open-rails/helpers/notify` | The in-app notice producer contract (`Publisher`); `notify/webhook` publishes over signed HTTP | pgx (`pgx.Tx`) and uuid |
| `github.com/open-rails/helpers/vault` | Keep one HashiCorp Vault client logged in: token, AppRole or Kubernetes, renewal and re-login | Vault API client |
| `github.com/open-rails/helpers/api/gin` | Gin writers, query binding and locale helpers | API helpers and Gin |
| `github.com/open-rails/helpers/river` | Initialize River tables and compose one host-owned client | River and pgx |
| `github.com/open-rails/helpers/deps` | Dependency supervision, Redis client, fallback switch, probe/status/metrics handlers | go-redis |
| `github.com/open-rails/helpers/cache` | Batch-first in-memory read-through cache for library clients | otter |
| `github.com/open-rails/helpers/ratelimit` | Sliding-window rate limiter, bounded memory / Redis / dependency-switched stores, policy catalog and Gin middleware | Gin, go-redis and deps |
| `github.com/open-rails/helpers/hostkit` | Startup-compiled HTTP host plumbing: trusted-proxy IP boundary, security headers, language resolver, precompressed static FS, CORS/mirror redirect, sub-handler mounting, and typed API errors | API helpers and Gin |
| `github.com/open-rails/helpers/apicontract` | AST-derived OpenAPI 3.1 and TypeScript contract generator, drift checker and runtime response validator for Gin hosts | `golang.org/x/tools` and `golang.org/x/mod` |

Import only the packages an application needs. The API core does not import Gin or River. Go builds the imported packages and their dependencies; all packages share this module's version and Go/toolchain requirements.

## Notices

A library that shows a user an in-app notice (a failed renewal, a reply) publishes it through the `notify.Publisher` its host wires: `Publish` shows or replaces a notice under the producer's own deterministic ID, `Withdraw` removes it. Each change carries the producer's `Sequence` for that notice, strictly increasing in commit order, so a late or retried change never undoes a newer one. A batch holds at most `MaxMutations` notices, each once; recipients are nonzero UUIDs (`CanonicalID`). An optional `pgx.Tx` joins a publisher on the inbox's own database; one over the network refuses it. An error wrapping `ErrInvalid` or `ErrConflict` is final; retry any other.

The inbox is User Intelligence's, which implements `Publisher` on its database. `notify/webhook.NewPublisher(webhook.Config{BaseURL, Producer, Secret})` publishes to a remote inbox's `POST {BaseURL}/notifications/{Producer}`, signed per Standard Webhooks (`Sign`, and `Verify` for the receiver); each call is one attempt, retried from the producer's own queue.

## API helpers

The core provides typed errors, stable type/code fields, optional request IDs, bounded/sanitized metadata, JSON writers and generic list/message/deletion responses. The Gin adapter delegates to those writers and adds pagination binding and locale middleware. It does not add a router or authentication system. Existing response bytes are retained, including omitted codes/discriminators and preserved request IDs.

## Authentication and user-directory contracts

The `auth` and `userinfo` packages, with their conformance test packages, now belong to AuthKit v1.24.0 in the same AuthKit Go module:

| Previous import | Current import |
| --- | --- |
| `github.com/open-rails/helpers/auth` | `github.com/open-rails/authkit/auth` |
| `github.com/open-rails/helpers/auth/authtest` | `github.com/open-rails/authkit/auth/authtest` |
| `github.com/open-rails/helpers/userinfo` | `github.com/open-rails/authkit/userinfo` |
| `github.com/open-rails/helpers/userinfo/userinfotest` | `github.com/open-rails/authkit/userinfo/userinfotest` |

The contracts use only the standard library, and their conformance packages add only their corresponding contract package. Importing them does not import, build or initialize AuthKit's service implementation. Custom host implementations remain supported.

These packages are removed from helpers in v1.11.0; there are no forwarding aliases. Update hosts and consuming libraries together because their `Identity`, `Scope`, `Credential`, `User` and related interfaces now have different Go package identities. Existing helpers tags remain available for applications that have not migrated. See [AuthKit's migration instructions](https://github.com/open-rails/authkit/blob/v1.24.0/docs/contract-packages.md).

## SMTP

`smtp.New(smtp.Config{Host, Port, Username, Password, From})` returns a `Sender`, so the email provider is configuration: SendGrid is `smtp.sendgrid.net:587` with username `apikey` and an API key with `mail.send` as the password; ZeptoMail, SES or a self-hosted server are another host. Port 465 is TLS from the first byte; any other port (0 is 587) upgrades with STARTTLS when offered, and must before credentials go to a host other than loopback. Authentication is PLAIN, else LOGIN. `From` is one RFC 5322 mailbox (`"Shop <support@shop.example>"`); a `Message` may carry its own. `Send(ctx, Message{To, ReplyTo, Subject, Text, HTML, Unsubscribe})` opens one connection per message (safe for concurrent use), bounded by `ctx` and `Timeout` (30s), and writes a multipart/alternative message with `Date`, `Message-ID` and encoded headers, and for an `Unsubscribe` URL `List-Unsubscribe` and `List-Unsubscribe-Post: List-Unsubscribe=One-Click` (RFC 8058); a refusal wraps the server's `*textproto.Error`. `CheckHealth` connects, negotiates TLS and authenticates without sending. No error carries the password. Applications name the settings `EMAIL_SMTP_HOST`, `EMAIL_SMTP_PORT`, `EMAIL_SMTP_USERNAME`, `EMAIL_SMTP_PASSWORD` and `EMAIL_SMTP_FROM`.

`smtptest.Start(t, smtptest.Options{...})` runs an SMTP server on 127.0.0.1 that captures and decodes what it receives (`Wait`, `Messages`), optionally requiring credentials, offering STARTTLS or speaking implicit TLS with a certificate `ClientTLS` trusts, refusing chosen recipients, and simulating an outage (`Outage`).

## Messages

A library that tells a person something (a sign-in code, a receipt) builds a `message.Message` and hands it to the `message.Sender` its host wires: the words and facts, never the layout or channel. `Message` has an optional stable `ID`, `To{UserID, Name, Email, Phone}` (`Name` addresses the person, such as in a greeting; senders do not show it), a dotted `Category` (`authkit.password_reset`), `Title`, plain-text `Body`, `Fields` (text, a one-time `FieldCode`, or `FieldData` that no direct sender shows; each may carry a stable `Key`, read with `Value(key)`, for a host that renders the message itself), an optional `Link{Label, URL}`, `Locale`, an optional `From` and `ReplyTo` (email only), a `Brand` naming the site look to send it in, `Sensitive` (a code or a sign-in or reset link: sent at once, never stored) and, on a marketing message, `Unsubscribe`: its one-click unsubscribe, an https URL that unsubscribes the person when posted to (RFC 8058). `Sender` is `Send` and `CheckHealth`. A destination the provider refuses for good is `*message.Refused` (`message.IsRefused`, with a `Reason` such as `opted_out`); a message with no address the sender reaches is `message.ErrNoAddress`.

- `email.New(email.Config{Transport: smtpSender, Brand, Brands})` renders one built-in layout (HTML, every value escaped, and plain text) in the message's brand and sends through `helpers/smtp`; a 5xx to `RCPT TO` is a refusal. A `Brand` is a `Name`, an optional `Logo{URL, Width, Height}` (160 by 40), a `Footer` and `Colors{Background, Text, Muted, Rule, Accent}` (hex; empty is the stock palette). `Brands` maps the brand a message names (one per site a host serves) to its look; a message naming no brand, or one the map lacks, gets `Brand`. An `Unsubscribe` is sent as the RFC 8058 headers and linked in the footer.
- `twilio.New(twilio.Config{AccountSID, AuthToken, MessagingServiceSID, Domain})` texts the body (else the title), the fields and the link, ends a code with `@Domain #code` (WebOTP), ignores `Unsubscribe` (Twilio handles STOP), and waits up to 12 seconds for Twilio's verdict; Twilio's codes for the number itself (21610 STOP, 21211, 21614, 21408, 21612, 30005, 30006, 30450, 30453) are refusals. `CheckHealth` checks the account, the Messaging Service and its senders (toll-free numbers need an approved verification) without sending.
- A host that wants a record of what was sent wires User Intelligence's `outbox` instead, which sends through these.

A sender that knows only a person's id (User Intelligence's inbox, OpenRails' built-in notifier) reads where to reach them from the `message.Contacts` its host wires: `Recipients(ctx, scope, ids)` returns the people among ids the directory holds, keyed by id, each with the name, email and phone it holds now; one it does not hold is absent. `Scope{Tenant, Issuer}` is whose people they are as the producer knows them: `Tenant` such as a merchant's id, `Issuer` the OpenID Connect issuer whose subjects the ids are (`""`, the host's own users). AuthKit's `Client.Contacts()` is the host's directory; `message.ContactsFunc` adapts a function.

## Vault

`vault.Login(ctx, vault.Config{Address, Namespace, Method, ...})` returns a `Session` without waiting on the network; `Client()` is the one `*vaultapi.Client` to hand to libraries. `Method` is `token` (`Token`; empty `Method` with a `Token` is token), `approle` (`RoleID`, `SecretID`) or `kubernetes` (`KubernetesRole`, `KubernetesJWT`); `Mount` is the auth method's path without `auth/` (default: the method's name). `SecretID` and `KubernetesJWT` are functions called for every login, so a rotated credential is used; the package reads no environment variables (not even `VAULT_TOKEN`) and no files. `CACert` is the PEM of a private CA (what `VAULT_CACERT` names) and, set, the only trust: the system roots are not consulted. The session logs in on its own goroutine with capped full-jitter backoff, renews the token while Vault allows, logs in again when renewal ends, and logs in again at once when a request through `Client()` is answered 403 and a token self-lookup is refused too (a 403 whose self-lookup succeeds is a policy denial). A static token is renewed while renewable and never reissued. `Probe` is nil only while authenticated and a self-lookup answers (register it with a `deps.Supervisor`); before the first login it returns `ErrNotAuthenticated` without a network call. `Close` stops it without revoking the token.

## River composition

For interval jobs use `river.NewPeriodicJob(cfg, interval, constructor, opts)`
and append its result to `cfg.PeriodicJobs`. `RunOnStart` then means "catch up
if overdue": a newly elected leader reads River's existing job timestamps and
preserves the remaining interval. Stable periodic IDs distinguish tenants and
apps. Completed/discarded job retention is kept at least as long as the longest
interval, so cleanup cannot erase a checkpoint before it is due. It adds no
tables, polling jobs or background loops. Manual/event-triggered inserts and
failed-job retries are not throttled. Cron schedules use River's native scheduler.

`river.ApplyMigrations(ctx, pool, river.MigrationOptions{Schema, Logger})` creates the selected schema and applies River's migrations under a database/schema advisory lock; `ValidateMigrations` takes the same options and only checks. An empty schema means `public`; a nil `Logger` means `slog.Default()`. Schema creation happens inside the lock, and the lock uses a dedicated connection so a host pool with `MaxConns=1` cannot stall itself. The host retains its pool; call this explicit initializer before starting workers or accepting requests that enqueue jobs.

`river.New` combines library contributions, validates registration and binds their producers to the same ordinary River client and actual host pool. Pass the same schema in `riverqueue.Config.Schema`; empty also means `public`. Construction does not migrate or start workers. The host starts/stops that client and retains ownership of the pool. These helpers add neither a scheduler nor billing logic.

Behind a transaction pooler (PgBouncer in transaction mode) River's `LISTEN` loses its notifications. `river.NewWithSession(ctx, pool, session, cfg, jobs...)` is `New` with the client working through `pool` and listening on a connection it dials from `session`, a direct `*pgxpool.Config` of the same database; nil `session` is `New`. `pool` then needs `DefaultQueryExecMode` `cache_describe`, `exec` or `simple_protocol`, else it is refused. The job table stays the truth: producers still poll every `FetchPollInterval`, and River pings and redials the listener, so a lost notification only delays a job. `river.Driver(pool, session)` is the same driver for a client built directly. Run `ApplyMigrations` on a direct pool: its lock is a session lock.

When importing both the helpers and upstream River, use a descriptive alias such as `riverhelpers` for `github.com/open-rails/helpers/river`.

## Dependency supervision

`deps.New()` supervises external dependencies. Each one is probed forever: every 10s (±10% jitter) while up, with full-jitter exponential backoff (500ms to 30s) while down, and it recovers after two consecutive successes. Optional dependencies go down on one failed probe, required ones after three (`DownAfter`, `ProbeTimeout` and `ProbeInterval`, the up-period, and `DownInterval`, the least period while failing, for probes that cost something, tune one dependency). `Dependency.Report(err)` marks it down on the first data-path connectivity error; a probe already in flight cannot undo that. `OnUp`/`OnDown` hooks run in order on their own goroutine with the supervisor's context; while they lag, pending transitions coalesce to one down plus the latest state, so a hung hook never stalls probing. Adding a dependency under an existing name replaces it; `OnClose` releases a probe's resources when it is replaced or the supervisor stops. `Supervisor.Retry` waits for a required dependency at startup instead of exiting. `AddPostgres` (built on `PostgresProbe`) checks Postgres over one dedicated connection, closed on replace and stop, so a saturated application pool does not read as an outage; `PostgresUnavailable` classifies connection-level errors. Transitions and `Retry` waits are logged to `WithLogger(l)`; nil means `slog.Default()`.

`deps.NewSwitch(dep, primary, newFallback)` serves the primary while the dependency is up and a local fallback otherwise. `deps.Call`/`deps.Do` retry a call once on the fallback when the primary is unreachable. Fallback state is replaced, never merged, on recovery. Use it only for state whose per-process scope is acceptable (caches, rate-limit windows); state other replicas must see belongs in Postgres.

`deps.NewRedis(RedisConfig)` returns a `redis.UniversalClient` without dialing: `master_name` with `sentinel_addrs` gives a Sentinel failover client (the Sentinel password defaults to `password`), otherwise one of `addrs` gives a plain client and several a cluster client. `AddRedis` registers it as optional; its probe writes a short-lived key, so a primary that refuses writes (`NOREPLICAS`, `READONLY`) is down too.

HTTP: `Gate()` is the application listener's handler and can bind before the application is built. It serves `/livez` (always 200, never checks dependencies) and `/readyz` (200 once `Open(app)` is called, 503 after `Drain()`), and returns 503 for everything else until `Open`. `OpsHandler()` adds `/statusz` (JSON per dependency) and `/metrics` (`app_ready`, `app_dependency_up{dependency,class}`, `app_dependency_transitions_total`, `Counter`s, `GaugeFunc` gauges and `CounterFunc` counters read at scrape time; names are validated and unique, label values escaped) for an internal port.

## Cache

`cache.New(cache.Options{...}, load)` returns a `*cache.Cache[K, V]` in front of `load(ctx, keys) (map[K]V, error)`; a key absent from the map is not found and is not cached. It holds mechanics only: the caller sets `Name`, `RefreshAfter` and `MaxStale` (required, `0 < RefreshAfter < MaxStale`); `LoadTimeout` (10s), `FailureBackoff` (5s), `MaxEntries` (10,000), `Clock` (real time) and `Logger` (`slog.Default()`) default.

- `Get(ctx, keys)` loads only missing keys, once across concurrent callers and overlapping batches. Loads run detached from the caller's cancellation, bounded by `LoadTimeout`; each caller still returns at its own deadline, and the load is still cached.
- After `RefreshAfter` the cached value is served while one background reload runs. A failed reload keeps the last good value until `MaxStale` after the last good load and retries at most once per `FailureBackoff`. A failed load of a key without a value returns that same error, without loading, for `FailureBackoff`.
- `Refresh(ctx, keys)` reloads now, joining an in-flight load, and waits; a failure keeps and returns the cached value with the error, and a not-found key is dropped.
- `Invalidate(keys...)`/`InvalidateAll()` win over in-flight loads and refreshes and clear recorded failures. `Close()` stops the background expiry goroutine of a cache being discarded; the cache still works after it.

Reload failures are logged to `Logger` (`cache=<Name>`). `cache.Snapshot()` returns per-`Name` counts for the process (hits, misses, stale serves, loads, load failures); export them with `deps.CounterFunc`:

```go
sup.CounterFunc("app_cache_events_total", "Cache events by cache name.", func() []deps.Sample {
	var out []deps.Sample
	for _, s := range cache.Snapshot() {
		for event, n := range map[string]uint64{"hit": s.Hits, "miss": s.Misses, "stale": s.StaleServes, "load": s.Loads, "load_failure": s.LoadFailures} {
			out = append(out, deps.Sample{Labels: []deps.Label{{"cache", s.Name}, {"event", event}}, Value: float64(n)})
		}
	}
	return out
})
```

The package wraps [otter v2](https://github.com/maypok86/otter) at a main-branch pseudo-version with the refresh-versus-invalidate and waiter-context fixes missing from v2.3.0; move to v2.4.0 once it is tagged.

## Rate limiting

`ratelimit` implements sliding-window rate limiting with no application-specific bucket names: hosts define their own `Policy` (`BucketSpec`) catalog and wire a `Store`.

- `NewCatalog(policies...)` validates a policy set (`Name`, `Limit > 0`, `Window >= 1ms`, `FailOpen`/`FailClosed`, defaulting empty to `FailClosed`); `Merge` and `MergeOverrides` apply runtime overrides without mutating the base catalog. `NewLimiter(store, policies, opts...)` and `NewLimiterFromCatalog(store, catalog, opts...)` require a `"default"` fallback policy (`DefaultPolicyName`).
- `NewMemoryStore(opts...)` is an in-process sliding-window store with bounded cardinality (`DefaultMemoryMaxEntries = 100_000`, `WithMemoryMaxEntries`) and periodic expired-key sweeps (`DefaultMemorySweepInterval = time.Minute`, `WithMemorySweepInterval`). `NewRedisStore(client, opts...)` implements the same sliding window over Redis/Garnet sorted sets with optimistic `WATCH`/`MULTI`/`EXEC`. `NewSwitchStore(dep, primary, fallbackOpts...)` gates `primary` on a `deps.Dependency` and falls back to a fresh per-process `MemoryStore` during outages.
- `NewIdentityResolver(extractUserID)` derives `ip`, `user` and `composite` keys from Gin requests (decoupled from any auth library via `UserIDExtractor`). `Middleware`, `MiddlewareWithResolver` and `CheckInHandler` bound backend lookups (`DefaultBackendTimeout = 500ms`, `WithBackendTimeout`), write `X-RateLimit-*` and `Retry-After` headers (`SetHeaders`, `WriteHeaders`, `FormatRetryAfter`), log to `WithLogger` (`slog.Default()`), and abort with HTTP 429 (`LimitedResponse`, customizable via `WithOnLimited`).

## Host HTTP kit

`hostkit` provides startup-compiled HTTP plumbing for Go/Gin host applications embedding AuthKit, ContentKit, OpenRails, and User Intelligence:

- **`TrustedProxy`**: `ParseTrustedProxies` accepts bare IPs or CIDRs once at startup (plus optional `WithCloudflareProxies(CloudflareRanges)` for deployments fronted by Cloudflare) and exposes `CIDRStrings()`, `IsTrusted`, `IsCloudflare`, and `Resolve(r)` (right-to-left `X-Forwarded-For` for generic trusted proxies; authoritative public `CF-Connecting-IP` strictly on verified Cloudflare hops). `Middleware()` / `GinMiddleware()` attach `(ClientIP, PeerTrusted, CloudflareTrusted)` to the request context while preserving the original socket peer in `r.RemoteAddr` for downstream engines (AuthKit, OpenRails, User Intelligence); `VisitorCountryCode(r)` and `(*TrustedProxy).VisitorCountryCode(r)` honor `CF-IPCountry` strictly on verified Cloudflare hops.
- **`SecurityHeaders`**: `NewSecurityHeaders(cfg)` precomputes `Content-Security-Policy`, `Permissions-Policy`, HSTS, and segment-boundary sensitive-prefix matching once at startup (`Apply`, `Middleware`, `GinMiddleware`).
- **`LanguageResolver`**: `NewLanguageResolver(cfg)` precomputes normalized supported languages and default fallback once at startup; resolves once per request (query → path prefix → cookie → `Accept-Language` → default) with zero per-request map allocations and stores the result on `r.Context()` (`Language`, `LanguageOrDefault`).
- **`EmbedStaticFS`**: indexes an immutable `fs.FS` once at startup (hiding `.br`/`.gz` siblings of existing files, precomputing `Content-Type`, `Cache-Control`, and sizes) and serves files with single-pass `Accept-Encoding` negotiation and zero per-request `fs.Stat` calls.
- **`CORSOriginValidator` & `NewMirrorHostRedirect`**: precompile O(1) lowercase origin/host sets at startup; `NewMirrorHostRedirect` excludes the canonical host and returns a nil-safe no-op when unconfigured.
- **`MountSubHandler` / `MountStrippedSubHandler` / `SubHandler`**: wire optional embedded `http.Handler` subtrees with canonical 503 JSON unavailable responses when nil.
- **Typed `APIError` & `WriteError`**: renders `*APIError` (with `Fields` and sanitized `Metadata`) and `*api.Error` into the canonical `{"error":{...}}` envelope via `errors.As`/`errors.Is` (plus optional `ErrorWriter` typed `MatchSentinel` matchers), scrubbing 500s without string-sniffing or response-buffering re-parses.

## API contract generator

`apicontract.Generate(dir, apicontract.Config{...})` loads a host Go module's Gin route registration entrypoint and handler ASTs, derives every operation's path/query/body/response schemas, middleware security/rate-limit/permission metadata and upstream mounts, and emits deterministic OpenAPI 3.1 JSON (`Contract.OpenAPI`) and TypeScript types (`Contract.TypeScript`). `apicontract.Main(cfg)` / `apicontract.RunCLI(cfg, args, stderr)` provide the `-check` and `-dir` CLI workflow so each host keeps only its declarative `Config` spec (mounts, middleware hooks, route metadata and custom binders). `apicontract.Load` / `ParseDocument` load the emitted OpenAPI JSON for runtime test assertions via `Document.Match` and `Document.ValidateResponse`.

## Migration

Replace the previous module imports with the corresponding packages in this module:

| Previous import | Shared import | Package name |
| --- | --- | --- |
| `github.com/open-rails/apikit` | `github.com/open-rails/helpers/api` | `api` |
| `github.com/open-rails/apikit/adapters/gin` | `github.com/open-rails/helpers/api/gin` | `ginapi` |
| `github.com/open-rails/riverkit` | `github.com/open-rails/helpers/river` | `river` |

No forwarding packages are provided at the old import paths. Libraries and hosts that exchange River contribution types must use the shared package paths; update those libraries before updating their host composers. MigrateKit imports do not change.

The API helpers preserve APIKit's response contract. Replacing older `doujins-org/ginapi` writers can change envelope semantics and requires application-level compatibility checks. See the [error envelope compatibility notes](api/compat/DECISION-object-discriminator.md) and [frozen HTTP/parser fixtures](api/compat/README.md) for the recorded differences.

## Injected-code scan

A reusable workflow scans a repository's tracked tree for the repo-injection worm (invisible padding, decode-and-eval, blockchain dead-drop C2, tampered build configs). Pin it by commit SHA:

```yaml
jobs:
  injection-scan:
    uses: open-rails/helpers/.github/workflows/injection-scan.yml@<helpers commit SHA>
```

Locally: `scripts/scan-injected-code.sh --root <repo>`. Rules, thresholds and exclusions are in [docs/injection-scan.md](docs/injection-scan.md).

## Validation

Use one entry point locally and in CI:

```sh
RIVER_TEST_DATABASE_URL='postgres://.../helpers_test?sslmode=disable' DEPS_TEST_REDIS_ADDR=127.0.0.1:6379 DEPS_TEST_SENTINEL_ADDR=127.0.0.1:26379 bash scripts/check.sh
```

It checks formatting, the single-module/package boundaries, vet/race tests, actual PostgreSQL River initialization/composition, Redis outage/recovery through a TCP cut, the frozen frontend-parser fixtures and reachable vulnerabilities. The PostgreSQL test login must be able to create temporary test databases; tests remove only their own databases/schemas. For a quick API-only check, run `go test ./api/...`.

`api/compat` contains frozen wire/parser evidence, not reverse dependencies on applications. Parser origins and test adaptations are documented in [SPA parser provenance](api/compat/spa/PROVENANCE.md).

## License

All packages are covered by the root [MIT license](LICENSE), which retains the copyrights of Shinobi Online LLC and Paul Fidika.
