package bot

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"xbet-api/internal/model"
	"xbet-api/internal/xbet"
)

const (
	searchLimit     = 20              // results shown at most
	searchDays      = 3               // upcoming window scanned per sport
	searchLiveCount = 300             // live events scanned across all sports
	searchOddsConc  = 5               // parallel odds fetches
	searchTimeout   = 25 * time.Second
	liveCacheTTL    = 15 * time.Second
	sportCacheTTL   = 60 * time.Second
	searchWaitTTL   = 5 * time.Minute
)

type cachedEvents struct {
	at  time.Time
	evs []model.Event
}

type eventCache struct {
	mu sync.Mutex
	m  map[string]cachedEvents
}

// squash lowercases text and removes everything except letters and digits,
// so "EA FC 26", "fc26" and "FC-26" all compare equal.
func squash(s string) string {
	var sb strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

// matches reports whether the squashed query appears in the league or team names.
func matches(e model.Event, q string) bool {
	return q != "" && strings.Contains(squash(e.LeagueName+" "+e.Home+" "+e.Away), q)
}

// loadEvents returns cached events for key, or calls load and caches the result.
func (b *Bot) loadEvents(key string, ttl time.Duration, load func() ([]model.Event, error)) ([]model.Event, error) {
	b.ec.mu.Lock()
	c, ok := b.ec.m[key]
	b.ec.mu.Unlock()
	if ok && time.Since(c.at) < ttl {
		return c.evs, nil
	}
	evs, err := load()
	if err != nil {
		return nil, err
	}
	b.ec.mu.Lock()
	b.ec.m[key] = cachedEvents{at: time.Now(), evs: evs}
	b.ec.mu.Unlock()
	return evs, nil
}

// searchEvents scans live events of all sports and upcoming events of the
// configured search sports (esports by default), keeping matches only.
// ok is false when every source failed.
func (b *Bot) searchEvents(ctx context.Context, q string) ([]model.Event, bool) {
	var all []model.Event
	ok := false

	live, err := b.loadEvents("live", liveCacheTTL, func() ([]model.Event, error) {
		return b.src.GetLiveEvents(ctx, 0, searchLiveCount)
	})
	if err != nil {
		log.Printf("bot: search live: %v", err)
	} else {
		ok = true
		all = append(all, live...)
	}

	for _, sid := range b.cfg.SearchSports {
		evs, err := b.loadEvents("sport:"+strconv.Itoa(sid), sportCacheTTL, func() ([]model.Event, error) {
			return b.src.GetAllEvents(ctx, sid, xbet.EventsParams{}, searchDays)
		})
		if err != nil {
			log.Printf("bot: search sport %d: %v", sid, err)
			continue
		}
		ok = true
		all = append(all, evs...)
	}

	seen := make(map[int64]bool)
	var out []model.Event
	for _, e := range all {
		if seen[e.ID] || !matches(e, q) {
			continue
		}
		seen[e.ID] = true
		out = append(out, e)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].IsLive() != out[j].IsLive() {
			return out[i].IsLive()
		}
		return out[i].StartTime.Before(out[j].StartTime)
	})
	return out, ok
}

// fillOdds fetches the 1X2 odds of matches that do not have them yet.
// Each goroutine writes only its own index, so no extra locking is needed.
func (b *Bot) fillOdds(ctx context.Context, evs []model.Event) {
	sem := make(chan struct{}, searchOddsConc)
	var wg sync.WaitGroup
	for i := range evs {
		if evs[i].MainOdds != nil {
			continue
		}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			d, err := b.game(ctx, evs[i].ID)
			if err == nil && d.MainOdds != nil {
				evs[i].MainOdds = d.MainOdds
			}
		}(i)
	}
	wg.Wait()
}

// searchPrompt asks the user to type a search query.
func (b *Bot) searchPrompt() screen {
	return screen{text: b.cfg.Texts["search_prompt"], kb: markup([]InlineKeyboardButton{b.home()})}
}

// searchScreen runs a search and renders the results with their odds.
func (b *Bot) searchScreen(ctx context.Context, query string) screen {
	q := squash(query)
	if q == "" {
		return b.searchPrompt()
	}
	sctx, cancel := context.WithTimeout(ctx, searchTimeout)
	defer cancel()

	evs, ok := b.searchEvents(sctx, q)
	if !ok {
		return b.errorScreen()
	}
	if len(evs) == 0 {
		text := fmt.Sprintf("🔎 «%s»\n\n%s", esc(query), b.cfg.Texts["search_empty"])
		kb := markup(
			[]InlineKeyboardButton{btn(b.btnText("search_again"), "search")},
			[]InlineKeyboardButton{b.home()},
		)
		return screen{text: text, kb: kb}
	}
	trimmed := false
	if len(evs) > searchLimit {
		evs = evs[:searchLimit]
		trimmed = true
	}
	b.fillOdds(sctx, evs)
	return b.searchResultsView(query, evs, trimmed)
}

// searchResultsView renders search results: each match with its 1X2 odds and a button.
func (b *Bot) searchResultsView(query string, evs []model.Event, trimmed bool) screen {
	var sb strings.Builder
	sb.WriteString(strings.ReplaceAll(b.cfg.Texts["search_title"], "{q}", esc(query)))
	fmt.Fprintf(&sb, "\n📄 <b>%d</b> مورد\n\n", len(evs))

	items := make([]InlineKeyboardButton, 0, len(evs))
	for _, e := range evs {
		if e.IsLive() {
			fmt.Fprintf(&sb, "🔴 <b>%s</b>\n", esc(e.LeagueName))
			fmt.Fprintf(&sb, "⚔️ %s vs %s · 🔴 زنده%s\n", esc(e.Home), esc(e.Away), scoreText(e))
		} else {
			fmt.Fprintf(&sb, "🟢 <b>%s</b>\n", esc(e.LeagueName))
			fmt.Fprintf(&sb, "⚔️ %s vs %s · 🕒 %s\n", esc(e.Home), esc(e.Away), e.StartTime.In(b.loc).Format("01/02 15:04"))
		}
		if o := e.MainOdds; o != nil {
			fmt.Fprintf(&sb, "   🔵 1: <b>%s</b>  ⚪ X: <b>%s</b>  🔴 2: <b>%s</b>\n",
				fmtOdds(o.Home), fmtOdds(o.Draw), fmtOdds(o.Away))
		} else {
			sb.WriteString("   ⏳ ضریب در دسترس نیست\n")
		}
		sb.WriteString("\n")

		label := upcomingLabel(e)
		if e.IsLive() {
			label = liveLabel(e)
		}
		items = append(items, btn(label, eventData(e.ID)))
	}
	if trimmed {
		sb.WriteString(b.cfg.Texts["search_trimmed"] + "\n")
	}
	sb.WriteString("<i>" + esc(b.cfg.Texts["disclaimer"]) + "</i>")

	rows := grid(items, 1)
	rows = append(rows, []InlineKeyboardButton{btn(b.btnText("search_again"), "search"), b.home()})
	return screen{text: sb.String(), kb: markup(rows...)}
}

// setWaiting remembers that the chat's next text message is a search query.
func (b *Bot) setWaiting(chatID int64, on bool) {
	b.waitMu.Lock()
	defer b.waitMu.Unlock()
	if on {
		b.waiting[chatID] = time.Now()
	} else {
		delete(b.waiting, chatID)
	}
}

// takeWaiting reports whether the chat is waiting for a query, and clears the flag.
func (b *Bot) takeWaiting(chatID int64) bool {
	b.waitMu.Lock()
	defer b.waitMu.Unlock()
	t, ok := b.waiting[chatID]
	if !ok {
		return false
	}
	delete(b.waiting, chatID)
	return time.Since(t) < searchWaitTTL
}
