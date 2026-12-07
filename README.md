![Laravel Go Page Visits](banners/laravel-go-page-visits.png)

# Laravel Go Page Visits

[![Release](https://img.shields.io/github/v/release/jeffersongoncalves/laravel-go-page-visits?style=flat-square)](https://github.com/jeffersongoncalves/laravel-go-page-visits/releases)
[![Tests](https://img.shields.io/github/actions/workflow/status/jeffersongoncalves/laravel-go-page-visits/tests.yml?branch=main&label=tests&style=flat-square)](https://github.com/jeffersongoncalves/laravel-go-page-visits/actions/workflows/tests.yml)
[![License](https://img.shields.io/github/license/jeffersongoncalves/laravel-go-page-visits?style=flat-square)](LICENSE.md)

Privacy-aware page-view tracking for [Laravel for Go](https://go.laravel.com):

- a web middleware stores each `GET` in the background (the response isn't delayed): device, browser, OS, geo, referer and its type, UTM tags, language, response time;
- bot flags: user agent, missing `Accept-Language`, forged search referers, user-agent farms, datacenter ASNs;
- hashed and anonymized IPs, per-field toggles, an analytics-only mode;
- a daily `page-visits:aggregate-and-prune` command that folds a day into `page_visit_daily_stats` and prunes old rows;
- per-IP export and erasure.

Go port of [jeffersongoncalves/laravel-page-visits](https://github.com/jeffersongoncalves/laravel-page-visits). It needs [laravel-go-visitor-fingerprint](https://github.com/jeffersongoncalves/laravel-go-visitor-fingerprint) for hashing, user-agent parsing, geo and referer classification.

> Laravel for Go is in beta (0.x). This module follows it and may break with it until 1.0.

## Installation

```bash
go get github.com/jeffersongoncalves/laravel-go-page-visits
```

```go
import (
	pagevisits "github.com/jeffersongoncalves/laravel-go-page-visits"
	visitorfingerprint "github.com/jeffersongoncalves/laravel-go-visitor-fingerprint"
)

laravel.Options{
	Packages: []laravel.Package{visitorfingerprint.New(), pagevisits.New()},
}
```

Registering adds the `page_visits` and `page_visit_daily_stats` migrations, appends `TrackVisits` to the web stack, and schedules `page-visits:aggregate-and-prune` daily at 02:30.

## Configuration

| Env | Default | Meaning |
|---|---|---|
| `PAGE_VISITS_STORE_BOTS` | `true` | `false`: bot requests aren't stored |
| `PAGE_VISITS_REQUIRE_ACCEPT_LANGUAGE` | `true` | No `Accept-Language` = bot |
| `PAGE_VISITS_FLAG_FORGED_SEARCH_REFERER` | `true` | `www.google.<your suffix>` = bot |
| `PAGE_VISITS_FARM_UA_IP_THRESHOLD` | `0` (off) | A user agent seen from more IPs than this in a day counts as a bot when aggregating |
| `PAGE_VISITS_STORE_DATACENTER` | `true` | `false`: datacenter visits aren't stored |
| `PAGE_VISITS_RETENTION_DAYS` | `400` | |
| `PAGE_VISITS_SCHEDULE_AGGREGATE_AND_PRUNE` | `true` | |
| `PAGE_VISITS_SCHEDULE_AGGREGATE_AND_PRUNE_TIME` | `02:30` | |
| `PAGE_VISITS_ANALYTICS_ONLY` | `false` | No `ip_*` or `user_agent_hash` stored |

Lists and toggles, in code:

```go
pagevisits.New(func(cfg *pagevisits.Config) {
	cfg.Exclude = append(cfg.Exclude, "dashboard/*") // path globs, no leading slash
	cfg.ExcludeRoutes = []string{"/s/{key}"}         // route pattern globs
	cfg.SkipStatusCodes = []string{"404", "5xx"}
	cfg.Track.IPAddress = false                      // stored as NULL
	cfg.Middleware = false                           // mount TrackVisits yourself
})
```

## Usage

```go
stat, err := pagevisits.From(r).Aggregate(r, date.Of(day)) // *PageVisitDailyStat
visits, err := pagevisits.ForIP(r, "203.0.113.9")         // data-subject export
deleted, err := pagevisits.ForgetIP(r, "203.0.113.9")     // right to erasure
```

```bash
go run . page-visits:aggregate-and-prune --date 2026-12-05
```

Rows are written in a goroutine after the response; a failure is logged, never returned to the visitor. `Wait()` blocks until pending writes finish (tests, graceful shutdown).

## Testing

```bash
go test ./...
```

## License

The MIT License (MIT). See [LICENSE](LICENSE.md).
