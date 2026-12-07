package pagevisits

import (
	"context"
	"flag"
	"fmt"
	"slices"
	"strconv"
	"time"

	visitorfingerprint "github.com/jeffersongoncalves/laravel-go-visitor-fingerprint"
	"go.laravel.com/console"
	"go.laravel.com/date"
	"go.laravel.com/db"
	"go.laravel.com/model"
	"go.laravel.com/schema"
)

// PageVisit is one stored page view.
type PageVisit struct {
	ID                     int64
	VisitedAt              time.Time
	Path                   string
	Route                  *string
	Method                 string
	StatusCode             *int
	IPHash                 *string
	IPAnonymized           *string
	IPVersion              *int
	DeviceType             *string
	Browser                *string
	BrowserVersion         *string
	OperatingSystem        *string
	OperatingSystemVersion *string
	Country                *string
	CountryCode            *string
	Region                 *string
	City                   *string
	Latitude               *float64
	Longitude              *float64
	Timezone               *string
	ISP                    *string `db:"isp"`
	ASN                    *string `db:"asn"`
	RefererURL             *string `db:"referer_url"`
	RefererHost            *string
	RefererType            *string
	BrowserLanguage        *string
	UserAgentHash          *string
	UTMSource              *string `db:"utm_source"`
	UTMMedium              *string `db:"utm_medium"`
	UTMCampaign            *string `db:"utm_campaign"`
	UTMTerm                *string `db:"utm_term"`
	UTMContent             *string `db:"utm_content"`
	IsBot                  bool
	IsDatacenter           bool
	ResponseTimeMS         *int `db:"response_time_ms"`
}

func (PageVisit) TableName() string { return "page_visits" }

// Counts is label → count.
type Counts map[string]int64

// PageVisitDailyStat is one aggregated UTC day.
type PageVisitDailyStat struct {
	ID                    int64
	Date                  date.Date
	VisitsCount           int64
	UniqueVisitsCount     int64
	BotVisitsCount        int64
	DatacenterVisitsCount int64
	DeviceStats           *db.JSON[Counts]
	BrowserStats          *db.JSON[Counts]
	OSStats               *db.JSON[Counts] `db:"os_stats"`
	CountryStats          *db.JSON[Counts]
	CityStats             *db.JSON[Counts]
	RefererStats          *db.JSON[Counts]
	RefererTypeStats      *db.JSON[Counts]
	UTMSourceStats        *db.JSON[Counts] `db:"utm_source_stats"`
	UTMMediumStats        *db.JSON[Counts] `db:"utm_medium_stats"`
	UTMCampaignStats      *db.JSON[Counts] `db:"utm_campaign_stats"`
	LanguageStats         *db.JSON[Counts]
	// HourlyStats is UTC hour ("0".."23") → count.
	HourlyStats *db.JSON[Counts]
	// ResponseTimeStats holds count, avg, min, max, p50, p95, p99 (ms), bots included; nil without data.
	ResponseTimeStats *db.JSON[Counts]
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

func (PageVisitDailyStat) TableName() string { return "page_visit_daily_stats" }

func counts(rows []*PageVisit, label func(*PageVisit) *string) *db.JSON[Counts] {
	out := Counts{}
	for _, row := range rows {
		if l := label(row); l != nil && *l != "" {
			out[*l]++
		}
	}
	j := db.NewJSON(out)
	return &j
}

// responseTimes is nearest-rank stats; nil without data.
func responseTimes(times []int64) *db.JSON[Counts] {
	if len(times) == 0 {
		return nil
	}
	slices.Sort(times)
	n := int64(len(times))
	rank := func(p int64) int64 { return times[max((p*n+99)/100, 1)-1] }
	var sum int64
	for _, t := range times {
		sum += t
	}
	j := db.NewJSON(Counts{"count": n, "avg": (sum + n/2) / n, "min": times[0], "max": times[n-1],
		"p50": rank(50), "p95": rank(95), "p99": rank(99)})
	return &j
}

// Aggregate folds one UTC day of visits into page_visit_daily_stats, replacing that day's row.
// Bots and user-agent farms go to BotVisitsCount; non-bot datacenter visits to
// DatacenterVisitsCount; everything else is the audience (VisitsCount, unique IPs and every
// breakdown).
func (p *Package) Aggregate(ctx context.Context, day date.Date) (*PageVisitDailyStat, error) {
	from, err := time.Parse(time.DateOnly, day.String())
	if err != nil {
		return nil, err
	}
	// ponytail: loads the day into memory; move to GROUP BY queries if a day gets too big.
	rows, err := model.Query[PageVisit]().WhereGe("visited_at", from).WhereLt("visited_at", from.Add(24*time.Hour)).Get(ctx)
	if err != nil {
		return nil, err
	}

	ips := map[string]map[string]bool{}
	for _, row := range rows {
		if row.UserAgentHash != nil && row.IPHash != nil {
			if ips[*row.UserAgentHash] == nil {
				ips[*row.UserAgentHash] = map[string]bool{}
			}
			ips[*row.UserAgentHash][*row.IPHash] = true
		}
	}
	farm := map[string]bool{}
	if limit := p.config.FarmUAIPThreshold; limit > 0 {
		for ua, set := range ips {
			if len(set) > limit {
				farm[ua] = true
			}
		}
	}
	bot := func(r *PageVisit) bool { return r.IsBot || (r.UserAgentHash != nil && farm[*r.UserAgentHash]) }

	stat := &PageVisitDailyStat{Date: day}
	var humans []*PageVisit
	var times []int64
	unique := map[string]bool{}
	for i := range rows {
		row := &rows[i]
		if row.ResponseTimeMS != nil {
			times = append(times, int64(*row.ResponseTimeMS))
		}
		switch {
		case bot(row):
			stat.BotVisitsCount++
		case row.IsDatacenter:
			stat.DatacenterVisitsCount++
		default:
			humans = append(humans, row)
			if row.IPHash != nil {
				unique[*row.IPHash] = true
			}
		}
	}
	stat.VisitsCount, stat.UniqueVisitsCount = int64(len(humans)), int64(len(unique))
	stat.DeviceStats = counts(humans, func(r *PageVisit) *string { return r.DeviceType })
	stat.BrowserStats = counts(humans, func(r *PageVisit) *string { return r.Browser })
	stat.OSStats = counts(humans, func(r *PageVisit) *string { return r.OperatingSystem })
	stat.CountryStats = counts(humans, func(r *PageVisit) *string { return r.CountryCode })
	stat.CityStats = counts(humans, func(r *PageVisit) *string { return r.City })
	stat.RefererStats = counts(humans, func(r *PageVisit) *string { return r.RefererHost })
	stat.RefererTypeStats = counts(humans, func(r *PageVisit) *string { return r.RefererType })
	stat.UTMSourceStats = counts(humans, func(r *PageVisit) *string { return r.UTMSource })
	stat.UTMMediumStats = counts(humans, func(r *PageVisit) *string { return r.UTMMedium })
	stat.UTMCampaignStats = counts(humans, func(r *PageVisit) *string { return r.UTMCampaign })
	stat.LanguageStats = counts(humans, func(r *PageVisit) *string { return r.BrowserLanguage })
	stat.HourlyStats = counts(humans, func(r *PageVisit) *string {
		hour := strconv.Itoa(r.VisitedAt.UTC().Hour())
		return &hour
	})
	stat.ResponseTimeStats = responseTimes(times)

	if _, err := model.Query[PageVisitDailyStat]().WhereEq("date", day).Delete(ctx); err != nil {
		return nil, err
	}
	return stat, model.Create(ctx, stat)
}

// Prune deletes visits older than retentionDays and returns how many.
func Prune(ctx context.Context, retentionDays int) (int64, error) {
	cutoff := time.Now().UTC().Add(-time.Duration(retentionDays) * 24 * time.Hour)
	return model.Query[PageVisit]().WhereLt("visited_at", cutoff).Delete(ctx)
}

// AggregateAndPrune aggregates day (zero: yesterday, UTC) and prunes past RetentionDays.
func (p *Package) AggregateAndPrune(ctx context.Context, day time.Time) (*PageVisitDailyStat, int64, error) {
	if day.IsZero() {
		day = time.Now().UTC().AddDate(0, 0, -1)
	}
	stat, err := p.Aggregate(ctx, date.Of(day))
	if err != nil {
		return nil, 0, err
	}
	pruned, err := Prune(ctx, p.config.RetentionDays)
	return stat, pruned, err
}

// ForIP returns every visit recorded for ip (matched by its salted hash), for a data-subject export.
func ForIP(ctx context.Context, ip string) ([]PageVisit, error) {
	return model.Query[PageVisit]().WhereEq("ip_hash", visitorfingerprint.From(ctx).HashIP(ip)).Get(ctx)
}

// ForgetIP deletes every visit recorded for ip (right to erasure) and returns how many.
func ForgetIP(ctx context.Context, ip string) (int64, error) {
	return model.Query[PageVisit]().WhereEq("ip_hash", visitorfingerprint.From(ctx).HashIP(ip)).Delete(ctx)
}

// AggregateAndPruneCommand is page-visits:aggregate-and-prune [--date YYYY-MM-DD].
type AggregateAndPruneCommand struct{ date string }

func (*AggregateAndPruneCommand) Name() string { return "page-visits:aggregate-and-prune" }
func (*AggregateAndPruneCommand) Description() string {
	return "Aggregate visits into page_visit_daily_stats and prune expired visit rows"
}
func (c *AggregateAndPruneCommand) Flags(flags *flag.FlagSet) {
	flags.StringVar(&c.date, "date", "", "Date to aggregate (`YYYY-MM-DD`), defaults to yesterday")
}
func (c *AggregateAndPruneCommand) Run(ctx context.Context, out *console.Console) error {
	var day time.Time
	if c.date != "" {
		parsed, err := time.Parse(time.DateOnly, c.date)
		if err != nil {
			return fmt.Errorf("--date: %w", err)
		}
		day = parsed
	}
	stat, pruned, err := From(ctx).AggregateAndPrune(ctx, day)
	if err != nil {
		return err
	}
	out.Successf("Aggregated %s: %d visits. Pruned %d visit row(s).", stat.Date, stat.VisitsCount, pruned)
	return nil
}

// Migrations creates page_visits and page_visit_daily_stats; Register adds them.
var Migrations = []db.Migration{
	{Name: "2026_12_06_000000_create_page_visits_table", Run: func(ctx context.Context) error {
		return schema.Create(ctx, "page_visits", func(t *schema.Blueprint) {
			t.ID()
			t.Timestamp("visited_at").Index()
			t.String("path").Length(255).Index()
			t.String("route").Length(255).Nullable()
			t.String("method").Length(10)
			t.Integer("status_code").Nullable()
			t.String("ip_hash").Length(64).Nullable().Index()
			t.String("ip_anonymized").Length(45).Nullable()
			t.Integer("ip_version").Nullable()
			t.String("device_type").Length(20).Nullable()
			for _, column := range []string{"browser", "browser_version", "operating_system", "operating_system_version", "country"} {
				t.String(column).Length(255).Nullable()
			}
			t.String("country_code").Length(2).Nullable()
			for _, column := range []string{"region", "city"} {
				t.String(column).Length(255).Nullable()
			}
			t.Double("latitude").Nullable()
			t.Double("longitude").Nullable()
			for _, column := range []string{"timezone", "isp", "asn"} {
				t.String(column).Length(255).Nullable()
			}
			t.Text("referer_url").Nullable()
			t.String("referer_host").Length(255).Nullable()
			t.String("referer_type").Length(20).Nullable()
			t.String("browser_language").Length(20).Nullable()
			t.String("user_agent_hash").Length(64).Nullable()
			for _, column := range []string{"utm_source", "utm_medium", "utm_campaign", "utm_term", "utm_content"} {
				t.String(column).Length(255).Nullable()
			}
			t.Boolean("is_bot").Default(false)
			t.Boolean("is_datacenter").Default(false)
			t.Integer("response_time_ms").Nullable()
		})
	}},
	{Name: "2026_12_06_000001_create_page_visit_daily_stats_table", Run: func(ctx context.Context) error {
		return schema.Create(ctx, "page_visit_daily_stats", func(t *schema.Blueprint) {
			t.ID()
			t.Date("date").Unique()
			for _, column := range []string{"visits_count", "unique_visits_count", "bot_visits_count", "datacenter_visits_count"} {
				t.BigInteger(column).Default(0)
			}
			for _, column := range []string{"device_stats", "browser_stats", "os_stats", "country_stats", "city_stats",
				"referer_stats", "referer_type_stats", "utm_source_stats", "utm_medium_stats", "utm_campaign_stats",
				"language_stats", "hourly_stats", "response_time_stats"} {
				t.JSON(column).Nullable()
			}
			t.Timestamps()
		})
	}},
}
