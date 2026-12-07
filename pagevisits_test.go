package pagevisits_test

import (
	"net/http/httptest"
	"testing"
	"time"

	visitorfingerprint "github.com/jeffersongoncalves/laravel-go-visitor-fingerprint"
	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/date"
	"go.laravel.com/db"
	"go.laravel.com/db/sqlite"
	"go.laravel.com/laraveltest"
	"go.laravel.com/model"
	"go.laravel.com/routing"
	"go.laravel.com/web"

	pv "github.com/jeffersongoncalves/laravel-go-page-visits"
)

const (
	chrome  = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"
	firefox = "Mozilla/5.0 (X11; Linux x86_64; rv:133.0) Gecko/20100101 Firefox/133.0"
)

func newApp(t *testing.T, configure ...func(cfg *pv.Config)) (*laraveltest.Client, *pv.Package) {
	t.Helper()
	tracker := pv.New(configure...)
	text := func(body string) func(*web.Request) *web.Response {
		return func(*web.Request) *web.Response { return web.Text(body) }
	}
	client := laraveltest.New(t, laravel.Options{
		Drivers:  []db.Driver{sqlite.Driver},
		Packages: []laravel.Package{visitorfingerprint.New(), tracker},
		Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
			route.Get("/", text("home"))
			route.Get("/posts/{post}", text("post"))
			route.Get("/admin", text("admin"))
		}},
	}, laraveltest.Env(map[string]string{
		"DATABASE_URL":                  "sqlite::memory:",
		"VISITOR_FINGERPRINT_HASH_SALT": "salt",
	}), laraveltest.RefreshDatabase)
	return client, tracker
}

func str(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func TestTheMiddlewareStoresPageViews(t *testing.T) {
	client, tracker := newApp(t)
	post := httptest.NewRequest("GET", "/posts/7?utm_source=news&utm_campaign=launch", nil)
	post.Header.Set("User-Agent", chrome)
	post.Header.Set("Accept-Language", "pt-BR,pt;q=0.9")
	post.Header.Set("Referer", "https://www.google.com/search?q=x")
	post.Header.Set("CF-IPCountry", "BR")
	post.RemoteAddr = "203.0.113.9:1234"
	client.Do(post).AssertOK()
	client.WithHeader("User-Agent", chrome).WithHeader("Accept-Language", "en").Get("/admin").AssertOK()
	client.WithHeader("User-Agent", "curl/8.0").Get("/").AssertOK()
	tracker.Wait()

	ctx := client.Context()
	rows, err := model.Query[pv.PageVisit]().Get(ctx)
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows = %d, %v (/admin is excluded)", len(rows), err)
	}
	var p, home pv.PageVisit
	for _, row := range rows {
		if row.Path == "posts/7" {
			p = row
		} else {
			home = row
		}
	}
	checks := map[string][2]string{
		"route":    {str(p.Route), "/posts/{post}"},
		"browser":  {str(p.Browser), "Chrome"},
		"os":       {str(p.OperatingSystem), "Windows"},
		"device":   {str(p.DeviceType), "desktop"},
		"language": {str(p.BrowserLanguage), "pt-BR"},
		"country":  {str(p.CountryCode), "BR"},
		"referer":  {str(p.RefererHost), "www.google.com"},
		"type":     {str(p.RefererType), "search"},
		"source":   {str(p.UTMSource), "news"},
		"campaign": {str(p.UTMCampaign), "launch"},
		"anon":     {str(p.IPAnonymized), "203.0.113.0"},
	}
	for name, c := range checks {
		if c[0] != c[1] {
			t.Errorf("%s = %q, want %q", name, c[0], c[1])
		}
	}
	if p.Method != "GET" || p.StatusCode == nil || *p.StatusCode != 200 || p.IsBot || len(str(p.IPHash)) != 64 || p.ResponseTimeMS == nil {
		t.Errorf("post = %+v", p)
	}
	if home.Path != "/" || !home.IsBot {
		t.Errorf("home = %+v (curl, no Accept-Language)", home)
	}
}

func TestAggregateSplitsAudienceBotsAndFarmsThenPrune(t *testing.T) {
	client, tracker := newApp(t, func(cfg *pv.Config) { cfg.FarmUAIPThreshold = 1 })
	ctx := client.Context()
	capture := func(ip, ua string, ms int) *pv.Capture {
		return &pv.Capture{Path: "/", Method: "GET", StatusCode: 200, IP: ip, UserAgent: ua, AcceptLanguage: "en",
			AppHost: "example.com", ResponseTime: time.Duration(ms) * time.Millisecond}
	}
	// Firefox from two IPs = a farm at threshold 1; Chrome from one IP twice = audience.
	for _, c := range []*pv.Capture{capture("10.0.0.1", chrome, 10), capture("10.0.0.1", chrome, 30),
		capture("10.0.0.2", firefox, 20), capture("10.0.0.3", firefox, 40)} {
		if _, err := tracker.Store(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	bot := capture("10.0.0.9", "curl/8.0", 50)
	bot.IsBot = true
	if _, err := tracker.Store(ctx, bot); err != nil {
		t.Fatal(err)
	}

	today := date.Of(time.Now().UTC())
	stat, err := tracker.Aggregate(ctx, today)
	if err != nil {
		t.Fatal(err)
	}
	if stat.VisitsCount != 2 || stat.UniqueVisitsCount != 1 || stat.BotVisitsCount != 3 || stat.DatacenterVisitsCount != 0 {
		t.Errorf("stat = %+v", stat)
	}
	if b := stat.BrowserStats.V; b["Chrome"] != 2 || b["Firefox"] != 0 {
		t.Errorf("browsers = %v", b)
	}
	if rt := stat.ResponseTimeStats.V; rt["count"] != 5 || rt["avg"] != 30 || rt["min"] != 10 || rt["max"] != 50 || rt["p50"] != 30 {
		t.Errorf("response times = %v", rt)
	}

	// Re-running replaces the day's row.
	if n, _ := model.Query[pv.PageVisitDailyStat]().Count(ctx); n != 1 {
		t.Errorf("daily rows = %d", n)
	}
	if _, err := tracker.Aggregate(ctx, today); err != nil {
		t.Fatal(err)
	}
	if n, _ := model.Query[pv.PageVisitDailyStat]().Count(ctx); n != 1 {
		t.Errorf("daily rows after rerun = %d", n)
	}

	if rows, _ := pv.ForIP(ctx, "10.0.0.1"); len(rows) != 2 {
		t.Errorf("ForIP = %d", len(rows))
	}
	if n, _ := pv.ForgetIP(ctx, "10.0.0.1"); n != 2 {
		t.Errorf("ForgetIP = %d", n)
	}
	if n, _ := pv.Prune(ctx, 400); n != 0 {
		t.Errorf("prune 400 = %d", n)
	}
	if n, _ := pv.Prune(ctx, -1); n != 3 {
		t.Errorf("prune all = %d", n)
	}
}

func TestForgedReferersAndDatacenterASNs(t *testing.T) {
	cases := []struct {
		host, referer string
		want          bool
	}{
		{"example.dev.br", "https://www.google.dev.br/", true},
		{"example.dev.br", "https://www.google.com/", false},
		{"example.com.br", "https://www.google.com.br/", false},
		{"example.io", "https://www.google.io/", false},
	}
	for _, c := range cases {
		if got := pv.ForgedSearchReferer(c.host, c.referer); got != c.want {
			t.Errorf("ForgedSearchReferer(%s, %s) = %v", c.host, c.referer, got)
		}
	}
	list := []string{"AS15169", "24940"}
	if !pv.IsDatacenter("AS15169 Google LLC", list) || !pv.IsDatacenter("as24940", list) || pv.IsDatacenter("AS1", list) || pv.IsDatacenter("", list) {
		t.Error("IsDatacenter")
	}
}
