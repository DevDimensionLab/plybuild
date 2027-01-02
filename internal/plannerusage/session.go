package plannerusage

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/workmeasure"
)

const (
	providerClaude = "claude"
	providerCodex  = "codex"
)

func Files(sessions workmeasure.Sessions, actor string) ([]string, error) {
	located, err := sessions.Locate(actor)
	if err != nil {
		return nil, err
	}
	return workmeasure.Files(actor, located)
}

type Day struct {
	Date      string  `json:"date"`
	Model     *string `json:"model"`
	New       *int64  `json:"new_tokens"`
	CacheRead *int64  `json:"cache_read_tokens"`
	Total     *int64  `json:"total_tokens"`
}

type HeldDays struct {
	Paths []string
	Days  []Day
}

type Reading struct {
	FirstEventAt time.Time
	StartModel   string
	Files        []workmeasure.FileMarks
	Held         []HeldDays
	Events       []workmeasure.Event
}

type holders struct {
	files []int
	sums  tally
}

type holdings []*holders

func (h *holdings) of(files []int) tally {
	i := slices.IndexFunc(*h, func(held *holders) bool { return slices.Equal(held.files, files) })
	if i < 0 {
		*h = append(*h, &holders{files: files, sums: tally{}})
		i = len(*h) - 1
	}
	return (*h)[i].sums
}

func Read(actor string, files []string, zone *time.Location, prefixes []int) (Reading, error) {
	if len(files) == 0 {
		return Reading{}, workmeasure.UsageSessionFileMissing
	}
	source, err := workmeasure.ReadSession(actor, files, prefixes)
	if err != nil {
		return Reading{}, err
	}
	if source.CompactionError != nil {
		return Reading{}, source.CompactionError
	}
	sums := holdings{}
	events := source.Compactions
	provider, _, _ := strings.Cut(actor, ":")
	for _, measured := range source.Calls {
		call := measured.Call
		cache := call.CacheRead
		if measured.InvalidCounts {
			return Reading{}, workmeasure.UsageUnknownFormat
		}
		if provider == providerCodex {
			if measured.Total == nil || *measured.Total == 0 {
				continue
			}
			if measured.NewTokens == nil {
				cache = nil
			}
		}
		sums.of(measured.Files).add(measured.At, zone, call.Model, measured.NewTokens, cache, measured.Total)
		events = append(events, measured.Event)
	}
	slices.SortFunc(sums, func(a, b *holders) int { return slices.Compare(a.files, b.files) })
	slices.SortStableFunc(events, workmeasure.CompareEvents)
	reading := Reading{FirstEventAt: source.FirstEventAt, StartModel: source.Model, Files: source.Files, Events: events}
	for _, held := range sums {
		paths := make([]string, len(held.files))
		for i, file := range held.files {
			paths[i] = files[file]
		}
		reading.Held = append(reading.Held, HeldDays{Paths: paths, Days: held.sums.days()})
	}
	return reading, nil
}

type amount struct {
	n       int64
	unknown bool
}

func (a *amount) add(n *int64) {
	if n == nil {
		a.unknown = true
		return
	}
	a.n += *n
}

func (a amount) value() *int64 {
	if a.unknown {
		return nil
	}
	return &a.n
}

type parts struct{ fresh, cacheRead, total amount }

type dayModel struct{ date, model string }

type tally map[dayModel]*parts

func (t tally) add(at time.Time, zone *time.Location, model string, fresh, cacheRead, total *int64) {
	key := dayModel{at.In(zone).Format(time.DateOnly), model}
	sum := t[key]
	if sum == nil {
		sum = &parts{}
		t[key] = sum
	}
	sum.fresh.add(fresh)
	sum.cacheRead.add(cacheRead)
	sum.total.add(total)
}

func (t tally) days() []Day {
	days := make([]Day, 0, len(t))
	for key, sum := range t {
		day := Day{Date: key.date, New: sum.fresh.value(), CacheRead: sum.cacheRead.value(), Total: sum.total.value()}
		if key.model != "" {
			day.Model = &key.model
		}
		days = append(days, day)
	}
	slices.SortFunc(days, func(a, b Day) int {
		return cmp.Or(cmp.Compare(a.Date, b.Date), cmp.Compare(modelName(a.Model), modelName(b.Model)))
	})
	return days
}

func modelName(model *string) string {
	if model == nil {
		return ""
	}
	return *model
}
