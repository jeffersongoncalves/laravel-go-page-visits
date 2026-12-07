// Package pagevisits is page-view tracking for Laravel for Go.
//
// The Track middleware (appended to the web stack) snapshots each GET after the response is
// built, then stores it in the background: device, browser, geo, referer, UTM tags, response
// time and a bot/datacenter flag. The page-visits:aggregate-and-prune command (scheduled
// daily) folds a day into page_visit_daily_stats and prunes rows past the retention window.
//
// It needs laravel-go-visitor-fingerprint registered too.
package pagevisits

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	visitorfingerprint "github.com/jeffersongoncalves/laravel-go-visitor-fingerprint"
	laravel "go.laravel.com"
	"go.laravel.com/model"
	"go.laravel.com/schedule"
	"go.laravel.com/web"
)

// Track holds per-field toggles: an off field is stored as NULL; the row is still written.
type Track struct {
	IPAddress, Browser, BrowserVersion, OperatingSystem, OperatingSystemVersion bool
	DeviceType, RefererURL, BrowserLanguage                                     bool
}

// Config holds the package settings. Env vars cover the switches; set the lists in code.
type Config struct {
	Track Track
	// Exclude lists path globs (* wildcard, no leading slash; / is the root) that aren't page views.
	Exclude []string
	// ExcludeRoutes lists route pattern globs, such as /s/{key}, for routes a path glob can't target.
	ExcludeRoutes []string
	// StoreBots is PAGE_VISITS_STORE_BOTS, default true. False = bot requests aren't stored.
	StoreBots bool
	// RequireAcceptLanguage is PAGE_VISITS_REQUIRE_ACCEPT_LANGUAGE, default true: no Accept-Language = bot.
	RequireAcceptLanguage bool
	// FlagForgedSearchReferer is PAGE_VISITS_FLAG_FORGED_SEARCH_REFERER, default true:
	// www.google.<app suffix> = bot.
	FlagForgedSearchReferer bool
	// FarmUAIPThreshold is PAGE_VISITS_FARM_UA_IP_THRESHOLD: a user agent seen from more distinct
	// IPs than this in a day counts as a bot when aggregating. 0 = off.
	FarmUAIPThreshold int
	// SkipStatusCodes are status codes not stored: exact (404) or x ranges (4xx, 50x).
	SkipStatusCodes []string
	// DatacenterASNs are flagged is_datacenter (AS optional); needs a geo driver that knows the ASN.
	DatacenterASNs []string
	// StoreDatacenter is PAGE_VISITS_STORE_DATACENTER, default true.
	StoreDatacenter bool
	// Middleware appends Track to the web stack. Default true.
	Middleware bool
	// RetentionDays is PAGE_VISITS_RETENTION_DAYS, default 400.
	RetentionDays int
	// ScheduleAt is PAGE_VISITS_SCHEDULE_AGGREGATE_AND_PRUNE_TIME (default 02:30);
	// PAGE_VISITS_SCHEDULE_AGGREGATE_AND_PRUNE=false sets "" (not scheduled).
	ScheduleAt string
	// AnalyticsOnly is PAGE_VISITS_ANALYTICS_ONLY, default false: no ip_* or user_agent_hash stored.
	AnalyticsOnly bool
}

// DefaultConfig is the config without env vars.
func DefaultConfig() Config {
	return Config{
		Track: Track{true, true, true, true, true, true, true, true},
		Exclude: []string{"admin", "admin/*", "app", "app/*", "sw.js", "manifest.json", "favicon.ico", "up",
			"og", "og/*", "sitemap.xml", "llms.txt", "robots.txt"},
		StoreBots: true, RequireAcceptLanguage: true, FlagForgedSearchReferer: true,
		DatacenterASNs: []string{
			"AS14618", "AS16509", // Amazon AWS
			"AS15169", "AS396982", // Google Cloud
			"AS8075",              // Microsoft Azure
			"AS132203", "AS45090", // Tencent Cloud
			"AS136907", // Huawei Cloud
			"AS14061",  // DigitalOcean
			"AS16276",  // OVH
			"AS24940",  // Hetzner
		},
		StoreDatacenter: true, Middleware: true, RetentionDays: 400, ScheduleAt: "02:30",
	}
}

// Package is the registered tracker.
type Package struct {
	configure []func(cfg *Config)
	config    Config
	pending   sync.WaitGroup
}

// New returns the package. configure runs after the env vars.
func New(configure ...func(cfg *Config)) *Package {
	cfg := DefaultConfig()
	for _, c := range configure {
		c(&cfg)
	}
	return &Package{configure: configure, config: cfg}
}

// Register reads PAGE_VISITS_*, adds the migrations, the middleware, the command and its schedule.
func (p *Package) Register(app *laravel.Registrar) error {
	env := app.Env()
	cfg := DefaultConfig()
	cfg.StoreBots = env.Bool("PAGE_VISITS_STORE_BOTS", cfg.StoreBots)
	cfg.RequireAcceptLanguage = env.Bool("PAGE_VISITS_REQUIRE_ACCEPT_LANGUAGE", cfg.RequireAcceptLanguage)
	cfg.FlagForgedSearchReferer = env.Bool("PAGE_VISITS_FLAG_FORGED_SEARCH_REFERER", cfg.FlagForgedSearchReferer)
	cfg.FarmUAIPThreshold = max(env.Int("PAGE_VISITS_FARM_UA_IP_THRESHOLD", 0), 0)
	cfg.StoreDatacenter = env.Bool("PAGE_VISITS_STORE_DATACENTER", cfg.StoreDatacenter)
	cfg.RetentionDays = env.Int("PAGE_VISITS_RETENTION_DAYS", cfg.RetentionDays)
	cfg.ScheduleAt = env.String("PAGE_VISITS_SCHEDULE_AGGREGATE_AND_PRUNE_TIME", cfg.ScheduleAt)
	if !env.Bool("PAGE_VISITS_SCHEDULE_AGGREGATE_AND_PRUNE", true) {
		cfg.ScheduleAt = ""
	}
	cfg.AnalyticsOnly = env.Bool("PAGE_VISITS_ANALYTICS_ONLY", false)
	for _, c := range p.configure {
		c(&cfg)
	}
	p.config = cfg
	app.Services(p)
	app.Migrations(Migrations...)
	app.Commands(&AggregateAndPruneCommand{})
	if cfg.ScheduleAt != "" {
		app.Schedule(func(_ context.Context, s *schedule.Schedule) {
			s.Call("page-visits:aggregate-and-prune", func(ctx context.Context) error {
				_, _, err := p.AggregateAndPrune(ctx, time.Time{})
				return err
			}).DailyAt(cfg.ScheduleAt)
		})
	}
	if cfg.Middleware {
		app.Middleware(func(m *laravel.Middleware) { m.Web.Append(TrackVisits{Package: p}) })
	}
	return nil
}

// From resolves the registered tracker.
func From(ctx context.Context) *Package { return laravel.ServicesOf[*Package](ctx) }

// Config returns the settings in use.
func (p *Package) Config() Config { return p.config }

// Wait blocks until the visits being stored in the background are written (tests, shutdown).
func (p *Package) Wait() { p.pending.Wait() }

// Capture is what the request goroutine snapshots; Store turns it into a row.
type Capture struct {
	Path, Route, Method string
	StatusCode          int
	IP                  string
	Header              http.Header // the request headers (the "headers" geo driver reads them)
	UserAgent           string
	RefererURL          string
	AcceptLanguage      string
	AppHost             string
	IsBot               bool
	UTM                 [5]string // utm_source, utm_medium, utm_campaign, utm_term, utm_content
	ResponseTime        time.Duration
}

var utmKeys = [5]string{"utm_source", "utm_medium", "utm_campaign", "utm_term", "utm_content"}

// CaptureRequest snapshots a request; nil when it isn't a tracked page view.
func (p *Package) CaptureRequest(r *web.Request) *Capture {
	cfg := p.config
	path := strings.TrimLeft(r.URL.Path, "/")
	if path == "" {
		path = "/"
	}
	route := r.Route().URI
	if r.Method != http.MethodGet || anyGlob(cfg.Exclude, path) || (route != "" && anyGlob(cfg.ExcludeRoutes, route)) {
		return nil
	}
	userAgent := r.Header.Get("User-Agent")
	acceptLanguage := strings.TrimSpace(r.Header.Get("Accept-Language"))
	referer := r.Header.Get("Referer")
	isBot := visitorfingerprint.IsBot(userAgent) ||
		(cfg.RequireAcceptLanguage && acceptLanguage == "") ||
		(cfg.FlagForgedSearchReferer && ForgedSearchReferer(r.Hostname(), referer))
	if isBot && !cfg.StoreBots {
		return nil
	}
	c := &Capture{Path: path, Route: route, Method: r.Method, IP: r.IP(), Header: r.Header.Clone(),
		UserAgent: userAgent, RefererURL: referer, AcceptLanguage: acceptLanguage, AppHost: r.Hostname(), IsBot: isBot}
	query := r.URL.Query()
	for i, key := range utmKeys {
		c.UTM[i] = query.Get(key)
	}
	return c
}

// skipped reports whether status matches SkipStatusCodes.
func (p *Package) skipped(status int) bool {
	code := strconv.Itoa(status)
	for _, pattern := range p.config.SkipStatusCodes {
		if glob(strings.ReplaceAll(strings.ToLower(pattern), "x", "*"), code) {
			return true
		}
	}
	return false
}

// TrackVisits captures every tracked GET and stores it in the background, so the response
// isn't delayed. A tracking failure never fails the request (it is logged).
type TrackVisits struct{ Package *Package }

// Handle implements web.Middleware.
func (m TrackVisits) Handle(r *web.Request, next web.Next) *web.Response {
	started := time.Now()
	capture := m.Package.CaptureRequest(r)
	res := next(r)
	status := res.Status
	if status == 0 {
		status = http.StatusOK
	}
	if capture == nil || m.Package.skipped(status) {
		return res
	}
	capture.StatusCode, capture.ResponseTime = status, time.Since(started)
	ctx := context.WithoutCancel(r.Context())
	m.Package.pending.Add(1)
	// ponytail: in-process, not durable (lost on crash); a queued job if that matters.
	go func() {
		defer m.Package.pending.Done()
		if _, err := m.Package.Store(ctx, capture); err != nil {
			slog.ErrorContext(ctx, "page-visits: storing a visit failed", "error", err)
		}
	}()
	return res
}

func clip(value string, limit int) *string {
	if value == "" {
		return nil
	}
	if runes := []rune(value); len(runes) > limit {
		value = string(runes[:limit])
	}
	return &value
}

func when(on bool, value string, limit int) *string {
	if !on {
		return nil
	}
	return clip(value, limit)
}

// Store writes a captured visit: hashes the IP, parses the user agent, geo-locates, classifies
// the referer. It returns nil when it's a datacenter visit and StoreDatacenter is off.
func (p *Package) Store(ctx context.Context, c *Capture) (*PageVisit, error) {
	cfg := p.config
	fp := visitorfingerprint.From(ctx)
	var geo visitorfingerprint.GeoLocation
	if c.IP != "" {
		geo = fp.GeoLocate(ctx, c.IP, c.Header)
	}
	datacenter := IsDatacenter(geo.ASN, cfg.DatacenterASNs)
	if datacenter && !cfg.StoreDatacenter {
		return nil, nil
	}

	track := cfg.Track
	ua := visitorfingerprint.ParseUserAgent(c.UserAgent)
	visit := &PageVisit{
		VisitedAt: time.Now().UTC(), Path: *clip(c.Path, 255), Route: clip(c.Route, 255), Method: c.Method,
		StatusCode: &c.StatusCode, IsBot: c.IsBot, IsDatacenter: datacenter,
		DeviceType:             when(track.DeviceType, visitorfingerprint.DeviceType(c.UserAgent), 20),
		Browser:                when(track.Browser, ua.Browser, 255),
		BrowserVersion:         when(track.BrowserVersion, ua.BrowserVersion, 255),
		OperatingSystem:        when(track.OperatingSystem, ua.OperatingSystem, 255),
		OperatingSystemVersion: when(track.OperatingSystemVersion, ua.OperatingSystemVersion, 255),
		Country:                clip(geo.Country, 255), CountryCode: clip(geo.CountryCode, 2), Region: clip(geo.Region, 255),
		City: clip(geo.City, 255), Latitude: geo.Latitude, Longitude: geo.Longitude, Timezone: clip(geo.Timezone, 255),
		ISP: clip(geo.ISP, 255), ASN: clip(geo.ASN, 255),
		BrowserLanguage: when(track.BrowserLanguage, visitorfingerprint.PreferredLanguage(c.AcceptLanguage), 20),
		UTMSource:       clip(c.UTM[0], 255), UTMMedium: clip(c.UTM[1], 255), UTMCampaign: clip(c.UTM[2], 255),
		UTMTerm: clip(c.UTM[3], 255), UTMContent: clip(c.UTM[4], 255),
	}
	ms := int(min(c.ResponseTime.Milliseconds(), 1<<31-1))
	visit.ResponseTimeMS = &ms
	if track.RefererURL {
		visit.RefererURL = clip(c.RefererURL, 2048)
		visit.RefererHost = clip(urlHost(c.RefererURL), 255)
		visit.RefererType = clip(fp.ClassifyReferer(c.RefererURL, c.AppHost), 20)
	}
	if !cfg.AnalyticsOnly {
		sum := sha256.Sum256([]byte(c.UserAgent))
		visit.UserAgentHash = clip(hex.EncodeToString(sum[:]), 64)
		if track.IPAddress && c.IP != "" {
			visit.IPHash = clip(fp.HashIP(c.IP), 64)
			visit.IPAnonymized = clip(visitorfingerprint.AnonymizeIP(c.IP), 45)
			if ip, err := netip.ParseAddr(c.IP); err == nil {
				version := 6
				if ip.Unmap().Is4() {
					version = 4
				}
				visit.IPVersion = &version
			}
		}
	}
	return visit, model.Create(ctx, visit)
}

// glob is Laravel's Str::is: * matches anything, everything else literally.
func glob(pattern, value string) bool {
	return regexp.MustCompile(`^` + strings.ReplaceAll(regexp.QuoteMeta(pattern), `\*`, `.*`) + `$`).MatchString(value)
}

func anyGlob(patterns []string, value string) bool {
	for _, pattern := range patterns {
		if glob(pattern, value) {
			return true
		}
	}
	return false
}

// urlHost is the lowercased host of an absolute URL.
func urlHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// ForgedSearchReferer: crawlers forge a search referer on the app's own suffix
// (www.google.dev.br for an app on example.dev.br). Suffixes real engines use (com, a ccTLD,
// com.<cc>, co.<cc>) are never flagged.
func ForgedSearchReferer(appHost, referer string) bool {
	_, suffix, ok := strings.Cut(strings.ToLower(appHost), ".")
	if !ok {
		return false
	}
	country := func(s string) bool { return len(s) == 2 && strings.Trim(s, "abcdefghijklmnopqrstuvwxyz") == "" }
	// ponytail: a forged google.com.br on a .com.br app passes; use an engine list if that shows up.
	if suffix == "com" || country(suffix) || country(strings.TrimPrefix(suffix, "com.")) || country(strings.TrimPrefix(suffix, "co.")) {
		return false
	}
	host := strings.TrimPrefix(urlHost(referer), "www.")
	for _, engine := range []string{"google", "bing", "yahoo", "duckduckgo", "baidu", "yandex"} {
		if host == engine+"."+suffix {
			return true
		}
	}
	return false
}

// IsDatacenter reports whether asn (AS15169 Google LLC) is in list (entries with or without AS).
func IsDatacenter(asn string, list []string) bool {
	number := func(value string) string {
		value = strings.TrimSpace(value)
		if len(value) >= 2 && strings.EqualFold(value[:2], "as") {
			value = value[2:]
		}
		end := strings.IndexFunc(value, func(r rune) bool { return r < '0' || r > '9' })
		if end < 0 {
			end = len(value)
		}
		return value[:end]
	}
	n := number(asn)
	if n == "" {
		return false
	}
	for _, entry := range list {
		if number(entry) == n {
			return true
		}
	}
	return false
}
