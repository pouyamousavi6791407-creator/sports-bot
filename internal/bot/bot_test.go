package bot

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"xbet-api/internal/model"
)

func mustConfig(t *testing.T) *Config {
	t.Helper()
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	return cfg
}

func testBot(t *testing.T) *Bot {
	t.Helper()
	return &Bot{
		cfg:   mustConfig(t),
		loc:   time.UTC,
		root:  context.Background(),
		games: make(map[int64]cachedGame),
		tr:    trackers{m: make(map[trackKey]*tracker)},
	}
}

// bigEvent builds a live event with the given number of markets; the first
// market has the given number of outcomes, the others have one each.
func bigEvent(outcomes, markets int) model.EventDetail {
	d := model.EventDetail{Event: model.Event{
		ID:         746855673,
		Home:       "Home FC",
		Away:       "Away FC",
		LeagueName: "Test League",
		Status:     model.StatusLive,
		StartTime:  time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC),
		Score:      map[string]int{"home": 1, "away": 0},
		MainOdds:   &model.Odds{Home: 1.8, Draw: 3.4, Away: 4.2},
	}}
	for m := 0; m < markets; m++ {
		mk := model.Market{ID: int64(100 + m), Name: fmt.Sprintf("Market %d", m)}
		n := 1
		if m == 0 {
			n = outcomes
		}
		for i := 0; i < n; i++ {
			mk.Outcomes = append(mk.Outcomes, model.Outcome{
				ID:   int64(5000000000 + i),
				Name: fmt.Sprintf("Outcome %d", i),
				Odds: 1.5 + float64(i)/10,
			})
		}
		d.Markets = append(d.Markets, mk)
	}
	return d
}

func callbacks(kb *InlineKeyboardMarkup) []string {
	var out []string
	if kb == nil {
		return out
	}
	for _, row := range kb.InlineKeyboard {
		for _, b := range row {
			out = append(out, b.CallbackData)
		}
	}
	return out
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func TestLoadConfigValid(t *testing.T) {
	cfg := mustConfig(t)
	if len(cfg.MainMenu) == 0 || len(cfg.Sports) == 0 {
		t.Fatal("menus.json must define main_menu and sports")
	}
}

// Telegram rejects callback_data longer than 64 bytes; every static button must fit.
func TestStaticCallbackDataFitsLimit(t *testing.T) {
	cfg := mustConfig(t)
	check := func(data string) {
		if len(data) > 64 {
			t.Fatalf("callback_data too long (%d bytes): %q", len(data), data)
		}
	}
	for _, row := range cfg.MainMenu {
		for _, b := range row {
			check(b.Data)
		}
	}
	for _, s := range cfg.Sports {
		check("sp:" + strconv.Itoa(s.ID))
	}
	check(cfg.Back.Data)
}

// Every outcome of a market must be reachable through the paged buttons.
func TestEveryOutcomeIsReachableAsButton(t *testing.T) {
	b := testBot(t)
	d := bigEvent(70, 1)
	seen := map[string]bool{}
	for p := 0; p < pageCount(70, outcomesPageSize); p++ {
		for _, cb := range callbacks(b.marketView(d, 100, p).kb) {
			if strings.HasPrefix(cb, "o:") {
				if len(cb) > 64 {
					t.Fatalf("outcome callback too long: %q", cb)
				}
				seen[cb] = true
			}
		}
	}
	if len(seen) != 70 {
		t.Fatalf("reachable outcome buttons = %d, want 70", len(seen))
	}
}

// Every market of an event must be reachable through the paged market list.
func TestEveryMarketIsReachable(t *testing.T) {
	b := testBot(t)
	d := bigEvent(1, 25)
	seen := map[string]bool{}
	for p := 0; p < pageCount(25, marketsPageSize); p++ {
		for _, cb := range callbacks(b.marketsListView(d, p).kb) {
			if strings.HasPrefix(cb, "mo:") {
				seen[cb] = true
			}
		}
	}
	if len(seen) != 25 {
		t.Fatalf("reachable market buttons = %d, want 25", len(seen))
	}
}

func TestTrackingControls(t *testing.T) {
	b := testBot(t)
	d := bigEvent(3, 2)
	const idStr = "746855673"

	live := callbacks(b.eventView(d, nil, modeNormal, time.Now()).kb)
	if !contains(live, "tr:"+idStr) {
		t.Fatal("a live event must offer the tracking button")
	}

	tracking := callbacks(b.eventView(d, nil, modeTracking, time.Now()).kb)
	if !contains(tracking, "ts:"+idStr) {
		t.Fatal("the tracking view must offer a stop button")
	}

	d.Status = model.StatusFinished
	finished := callbacks(b.eventView(d, nil, modeNormal, time.Now()).kb)
	if contains(finished, "tr:"+idStr) {
		t.Fatal("a finished event must not offer tracking")
	}
}

func TestOddsIconsAndArrows(t *testing.T) {
	if oddsIcon(1.07, false) != "🟢" || oddsIcon(2.5, false) != "🔵" || oddsIcon(7.5, false) != "🟠" {
		t.Fatal("odds color icons are wrong")
	}
	if oddsIcon(1.07, true) != "🔒" {
		t.Fatal("locked outcomes must show the lock icon")
	}
	if trend(2.0, 1.5, true) != " ⬆️" || trend(1.5, 2.0, true) != " ⬇️" {
		t.Fatal("odds movement arrows are wrong")
	}
	if trend(1.5, 1.5, true) != "" || trend(1.5, 0, true) != "" {
		t.Fatal("unchanged or unknown odds must show no arrow")
	}
}

func TestPaginationHelpers(t *testing.T) {
	if pageCount(31, 30) != 2 {
		t.Fatal("pageCount(31,30) must be 2")
	}
	if s, e := pageBounds(1, 30, 31); s != 30 || e != 31 {
		t.Fatalf("pageBounds = %d,%d", s, e)
	}
	if clampPage(5, 2) != 1 || clampPage(-1, 2) != 0 {
		t.Fatal("clampPage is wrong")
	}
}

func TestMenuRendersFromJSON(t *testing.T) {
	cfg := mustConfig(t)
	b := &Bot{cfg: cfg}
	s := b.route(context.Background(), "menu")
	if s.text != cfg.Texts["welcome"] {
		t.Fatal("menu text must come from menus.json")
	}
	if s.kb == nil || len(s.kb.InlineKeyboard) != len(cfg.MainMenu) {
		t.Fatal("main keyboard rows mismatch")
	}
}

func TestHelpScreenHasHomeButton(t *testing.T) {
	cfg := mustConfig(t)
	b := &Bot{cfg: cfg}
	s := b.route(context.Background(), "help")
	if s.kb == nil || s.kb.InlineKeyboard[0][0].CallbackData != cfg.Back.Data {
		t.Fatal("help screen must offer the home button")
	}
}

func TestClipKeepsTelegramLimit(t *testing.T) {
	out := clip(strings.Repeat("سلام\n", 3000))
	if n := len([]rune(out)); n > maxMessageRunes+2 {
		t.Fatalf("clipped text is %d runes, limit is %d", n, maxMessageRunes)
	}
}

func TestPlainTextStripsHTML(t *testing.T) {
	got := plainText("<p>Hello &amp; <b>world</b></p><p>Next</p>")
	want := "Hello & world\nNext"
	if got != want {
		t.Fatalf("plainText = %q, want %q", got, want)
	}
}

func TestOddsFormatting(t *testing.T) {
	if fmtOdds(0) != "-" {
		t.Fatal("zero odds should render as -")
	}
	if fmtOdds(1.5) != "1.50" {
		t.Fatalf("fmtOdds(1.5) = %q", fmtOdds(1.5))
	}
}
