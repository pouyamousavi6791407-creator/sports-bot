// Package bot implements the Telegram front-end for the 1xbet feed API.
package bot

import (
	"context"
	"fmt"
	"html"
	"log"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // embedded zone database so Asia/Tehran works in slim containers

	"xbet-api/internal/model"
	"xbet-api/internal/xbet"
)

const (
	liveLimit        = 30
	upcomingLimit    = 20
	champLimit       = 15
	resultGamesLimit = 12
	rulesLimit       = 20
	marketsPageSize  = 12 // market buttons per page
	outcomesPageSize = 30 // outcome buttons per page (all outcomes are reachable via pages)
	outcomeCols      = 2
	gameTTL          = 15 * time.Second
	gameCacheMax     = 500
	maxMessageRunes  = 4000
	toastMaxRunes    = 190
	secondsPerDay    = 86400
)

var (
	tagPattern = regexp.MustCompile(`<[^>]*>`)
	brPattern  = regexp.MustCompile(`(?i)<br\s*/?>|</p>|</li>`)
)

// commandRoutes maps slash commands to the same callbacks the buttons use.
var commandRoutes = map[string]string{
	"/start":   "menu",
	"/menu":    "menu",
	"/help":    "help",
	"/live":    "live",
	"/sports":  "sports",
	"/results": "results",
	"/rules":   "rules",
}

// viewMode controls the buttons and notes of the event screen.
type viewMode int

const (
	modeNormal   viewMode = iota
	modeTracking          // live tracking running on this message
	modeEnded             // tracking stopped by timeout or failure
)

// Bot connects Telegram updates to the 1xbet data source.
type Bot struct {
	tg    *Client
	src   *xbet.Client
	cfg   *Config
	loc   *time.Location
	root  context.Context
	mu    sync.Mutex
	games map[int64]cachedGame
	tr    trackers
	ec    eventCache
	waitMu  sync.Mutex
	waiting map[int64]time.Time
}

type cachedGame struct {
	at time.Time
	d  model.EventDetail
}

// screen is one bot message: text plus an inline keyboard.
type screen struct {
	text string
	kb   *InlineKeyboardMarkup
}

// New creates a Bot. The token is used only for Telegram API calls.
func New(token string, src *xbet.Client, cfg *Config) *Bot {
	loc, err := time.LoadLocation("Asia/Tehran")
	if err != nil {
		loc = time.UTC
	}
	return &Bot{
		tg:    NewClient(token),
		src:   src,
		cfg:   cfg,
		loc:   loc,
		root:  context.Background(),
		games: make(map[int64]cachedGame),
		tr:    trackers{m: make(map[trackKey]*tracker)},
		ec:    eventCache{m: make(map[string]cachedEvents)},
		waiting: make(map[int64]time.Time),
	}
}

// Run long-polls Telegram for updates until ctx is cancelled.
func (b *Bot) Run(ctx context.Context) error {
	b.root = ctx
	if err := b.tg.DeleteWebhook(ctx); err != nil {
		log.Printf("bot: deleteWebhook: %v", err)
	}
	var offset int64
	backoff := time.Second
	for {
		ups, err := b.tg.GetUpdates(ctx, offset, 50)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			log.Printf("bot: getUpdates: %v", err)
			if !sleep(ctx, backoff) {
				return nil
			}
			if backoff < 30*time.Second {
				backoff *= 2
			}
			continue
		}
		backoff = time.Second
		for _, u := range ups {
			offset = u.UpdateID + 1
			go b.handle(ctx, u)
		}
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// handle processes one update. A panic in one handler never stops the bot.
func (b *Bot) handle(ctx context.Context, u Update) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("bot: recovered from panic: %v", r)
		}
	}()
	hctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	switch {
	case u.CallbackQuery != nil:
		b.onCallback(hctx, u.CallbackQuery)
	case u.Message != nil && strings.TrimSpace(u.Message.Text) != "":
		b.onMessage(hctx, u.Message)
	}
}

func (b *Bot) onMessage(ctx context.Context, m *Message) {
	text := strings.TrimSpace(m.Text)
	first := strings.Fields(text)[0]
	cmd := strings.ToLower(strings.SplitN(first, "@", 2)[0])

	// A plain text message right after tapping "search" is the query.
	if !strings.HasPrefix(first, "/") && b.takeWaiting(m.Chat.ID) {
		b.show(ctx, m.Chat.ID, 0, b.searchScreen(ctx, text))
		return
	}
	if cmd == "/search" {
		query := strings.TrimSpace(strings.TrimPrefix(text, first))
		if query == "" {
			b.setWaiting(m.Chat.ID, true)
			b.show(ctx, m.Chat.ID, 0, b.searchPrompt())
			return
		}
		b.setWaiting(m.Chat.ID, false)
		b.show(ctx, m.Chat.ID, 0, b.searchScreen(ctx, query))
		return
	}

	b.setWaiting(m.Chat.ID, false)
	data := "menu"
	if route, ok := commandRoutes[cmd]; ok {
		data = route
	}
	b.show(ctx, m.Chat.ID, 0, b.route(ctx, data))
}

func (b *Bot) onCallback(ctx context.Context, q *CallbackQuery) {
	if strings.HasPrefix(q.Data, "o:") {
		b.outcomeToast(ctx, q.ID, q.Data)
		return
	}
	if q.Data == "search" {
		chat := q.From.ID
		if q.Message != nil {
			chat = q.Message.Chat.ID
		}
		b.setWaiting(chat, true)
	}
	if q.Message == nil {
		b.answer(ctx, q.ID, "")
		b.show(ctx, q.From.ID, 0, b.route(ctx, q.Data))
		return
	}

	k := trackKey{chat: q.Message.Chat.ID, msg: q.Message.MessageID}
	key, arg, _ := strings.Cut(q.Data, ":")
	if key == "tr" {
		b.startFromButton(ctx, q.ID, k, arg)
		return
	}

	data := q.Data
	if key == "ts" {
		data = "ev:" + arg
	}
	// Any other navigation on this message ends live tracking for it.
	b.stopTracking(k)
	b.answer(ctx, q.ID, "")
	b.show(ctx, k.chat, k.msg, b.route(ctx, data))
}

// startFromButton handles the "live tracking" button.
func (b *Bot) startFromButton(ctx context.Context, qid string, k trackKey, arg string) {
	eid, ok := parseInt64(arg)
	if !ok {
		b.answer(ctx, qid, "")
		return
	}
	d, err := b.fetchFresh(ctx, eid)
	if err != nil {
		log.Printf("bot: start tracking %d: %v", eid, err)
		b.answer(ctx, qid, b.cfg.Texts["toast_error"])
		return
	}
	if d.Status != model.StatusLive {
		b.answer(ctx, qid, b.cfg.Texts["not_live"])
		b.show(ctx, k.chat, k.msg, b.eventView(d, nil, modeNormal, time.Now()))
		return
	}
	if !b.startTracking(k, eid) {
		b.answer(ctx, qid, b.cfg.Texts["track_limit"])
		return
	}
	b.answer(ctx, qid, "")
	b.show(ctx, k.chat, k.msg, b.eventView(d, nil, modeTracking, time.Now()))
}

// outcomeToast shows the full name and odds of a tapped outcome button.
func (b *Bot) outcomeToast(ctx context.Context, qid, data string) {
	parts := strings.Split(data, ":")
	if len(parts) != 4 {
		b.answer(ctx, qid, "")
		return
	}
	eid, ok1 := parseInt64(parts[1])
	mid, ok2 := parseInt64(parts[2])
	oid, ok3 := parseInt64(parts[3])
	if !ok1 || !ok2 || !ok3 {
		b.answer(ctx, qid, "")
		return
	}
	d, err := b.game(ctx, eid)
	if err != nil {
		b.answer(ctx, qid, b.cfg.Texts["toast_error"])
		return
	}
	m, ok := findMarket(d, mid)
	if !ok {
		b.answer(ctx, qid, b.cfg.Texts["toast_missing"])
		return
	}
	o, ok := findOutcome(m, oid)
	if !ok {
		b.answer(ctx, qid, b.cfg.Texts["toast_missing"])
		return
	}
	if m.Locked || o.Locked {
		b.answer(ctx, qid, b.cfg.Texts["toast_locked"])
		return
	}
	b.answer(ctx, qid, m.Name+"\n"+o.Name+": "+fmtOdds(o.Odds))
}

// answer acknowledges a button press with an optional toast text.
func (b *Bot) answer(ctx context.Context, qid, text string) {
	if err := b.tg.AnswerCallbackQuery(ctx, qid, truncate(text, toastMaxRunes)); err != nil {
		log.Printf("bot: answerCallbackQuery: %v", err)
	}
}

// show edits the pressed message in place when possible, else sends a new one.
func (b *Bot) show(ctx context.Context, chatID, messageID int64, s screen) {
	text := clip(s.text)
	if messageID != 0 {
		err := b.tg.EditMessageText(ctx, chatID, messageID, text, s.kb)
		if err == nil || isNotModified(err) {
			return
		}
		log.Printf("bot: editMessageText: %v", err)
	}
	if _, err := b.tg.SendMessage(ctx, chatID, text, s.kb); err != nil {
		log.Printf("bot: sendMessage: %v", err)
	}
}

// route turns callback data like "ev:123" or "mo:123:45:1" into a screen.
func (b *Bot) route(ctx context.Context, data string) screen {
	key, arg, _ := strings.Cut(data, ":")
	switch key {
	case "live":
		return b.liveScreen(ctx)
	case "sports":
		return b.sportsScreen()
	case "sp":
		return b.upcomingScreen(ctx, arg)
	case "ev":
		return b.eventScreen(ctx, arg)
	case "mk":
		return b.marketsScreen(ctx, arg)
	case "mo":
		return b.marketScreen(ctx, arg)
	case "results":
		return b.resultSportsScreen(ctx)
	case "rs":
		return b.resultChampsScreen(ctx, arg)
	case "rc":
		return b.resultGamesScreen(ctx, arg)
	case "rules":
		return b.rulesScreen(ctx)
	case "ru":
		return b.ruleScreen(ctx, arg)
	case "search":
		return b.searchPrompt()
	case "help":
		return b.helpScreen()
	default:
		return b.menuScreen()
	}
}

// ---- keyboard helpers ----

func btn(text, data string) InlineKeyboardButton {
	return InlineKeyboardButton{Text: text, CallbackData: data}
}

func (b *Bot) home() InlineKeyboardButton {
	return btn(b.cfg.Back.Text, b.cfg.Back.Data)
}

func (b *Bot) btnText(key string) string {
	return b.cfg.Buttons[key]
}

func markup(rows ...[]InlineKeyboardButton) *InlineKeyboardMarkup {
	return &InlineKeyboardMarkup{InlineKeyboard: rows}
}

// grid lays items out with cols buttons per row.
func grid(items []InlineKeyboardButton, cols int) [][]InlineKeyboardButton {
	var rows [][]InlineKeyboardButton
	for i := 0; i < len(items); i += cols {
		rows = append(rows, items[i:min(i+cols, len(items))])
	}
	return rows
}

// pageNav builds the prev / "page x/y" / next row. dataFor builds the callback
// data for a given page index.
func (b *Bot) pageNav(page, pages int, dataFor func(int) string) []InlineKeyboardButton {
	var nav []InlineKeyboardButton
	if page > 0 {
		nav = append(nav, btn(b.btnText("prev"), dataFor(page-1)))
	}
	nav = append(nav, btn(fmt.Sprintf("📄 %d/%d", page+1, pages), dataFor(page)))
	if page+1 < pages {
		nav = append(nav, btn(b.btnText("next"), dataFor(page+1)))
	}
	return nav
}

func eventData(id int64) string {
	return "ev:" + strconv.FormatInt(id, 10)
}

// ---- simple screens ----

func (b *Bot) menuScreen() screen {
	rows := make([][]InlineKeyboardButton, 0, len(b.cfg.MainMenu))
	for _, r := range b.cfg.MainMenu {
		row := make([]InlineKeyboardButton, 0, len(r))
		for _, x := range r {
			row = append(row, btn(x.Text, x.Data))
		}
		rows = append(rows, row)
	}
	return screen{text: b.cfg.Texts["welcome"], kb: markup(rows...)}
}

func (b *Bot) helpScreen() screen {
	return screen{text: b.cfg.Texts["help"], kb: markup([]InlineKeyboardButton{b.home()})}
}

func (b *Bot) errorScreen() screen {
	return screen{text: b.cfg.Texts["error"], kb: markup([]InlineKeyboardButton{b.home()})}
}

func (b *Bot) emptyScreen(title string, nav ...InlineKeyboardButton) screen {
	rows := [][]InlineKeyboardButton{append(nav, b.home())}
	return screen{text: title + "\n\n" + b.cfg.Texts["empty"], kb: markup(rows...)}
}

func (b *Bot) sportsScreen() screen {
	items := make([]InlineKeyboardButton, 0, len(b.cfg.Sports))
	for _, s := range b.cfg.Sports {
		items = append(items, btn(s.Text, "sp:"+strconv.Itoa(s.ID)))
	}
	rows := append(grid(items, 2), []InlineKeyboardButton{b.home()})
	return screen{text: b.cfg.Texts["sports_title"], kb: markup(rows...)}
}

func (b *Bot) liveScreen(ctx context.Context) screen {
	evs, err := b.src.GetLiveEvents(ctx, 0, liveLimit)
	if err != nil {
		log.Printf("bot: live events: %v", err)
		return b.errorScreen()
	}
	if len(evs) == 0 {
		return b.emptyScreen(b.cfg.Texts["live_title"])
	}
	items := make([]InlineKeyboardButton, 0, len(evs))
	for _, e := range evs {
		items = append(items, btn(liveLabel(e), eventData(e.ID)))
	}
	text := fmt.Sprintf("%s\n\n🔥 <b>%d</b> بازی در حال برگزاری\nیکی را انتخاب کنید 👇",
		b.cfg.Texts["live_title"], len(evs))
	rows := append(grid(items, 1), []InlineKeyboardButton{b.home()})
	return screen{text: text, kb: markup(rows...)}
}

func (b *Bot) upcomingScreen(ctx context.Context, arg string) screen {
	id, err := strconv.Atoi(arg)
	if err != nil {
		return b.menuScreen()
	}
	evs, err := b.src.GetEvents(ctx, id, xbet.EventsParams{Count: upcomingLimit})
	if err != nil {
		log.Printf("bot: upcoming sport %d: %v", id, err)
		return b.errorScreen()
	}
	backSports := btn(b.btnText("back_sports"), "sports")
	if len(evs) == 0 {
		return b.emptyScreen(b.cfg.Texts["upcoming_title"], backSports)
	}
	items := make([]InlineKeyboardButton, 0, len(evs))
	for _, e := range evs {
		items = append(items, btn(upcomingLabel(e), eventData(e.ID)))
	}
	name := b.cfg.sportText(id)
	if name == "" {
		name = "رشته #" + arg
	}
	text := fmt.Sprintf("%s\n%s\n\n📅 <b>%d</b> بازی پیش رو\nیکی را انتخاب کنید 👇",
		b.cfg.Texts["upcoming_title"], esc(name), len(evs))
	rows := append(grid(items, 1), []InlineKeyboardButton{backSports, b.home()})
	return screen{text: text, kb: markup(rows...)}
}

// ---- event, markets and outcomes ----

func (b *Bot) eventScreen(ctx context.Context, arg string) screen {
	eid, ok := parseInt64(arg)
	if !ok {
		return b.menuScreen()
	}
	d, err := b.game(ctx, eid)
	if err != nil {
		log.Printf("bot: event %d: %v", eid, err)
		return b.errorScreen()
	}
	return b.eventView(d, nil, modeNormal, time.Now())
}

// eventView renders the event screen. prev (optional) is the previous snapshot,
// used to show odds movement with arrows.
func (b *Bot) eventView(d model.EventDetail, prev *model.EventDetail, mode viewMode, now time.Time) screen {
	idStr := strconv.FormatInt(d.ID, 10)

	var sb strings.Builder
	fmt.Fprintf(&sb, "🏆 <b>%s</b>\n", esc(d.LeagueName))
	fmt.Fprintf(&sb, "⚔️ <b>%s</b>  vs  <b>%s</b>\n", esc(d.Home), esc(d.Away))
	fmt.Fprintf(&sb, "🕒 %s\n", d.StartTime.In(b.loc).Format("2006/01/02 15:04"))
	fmt.Fprintf(&sb, "📡 %s\n", statusLabel(d.Event))
	if o := d.MainOdds; o != nil {
		var ph, pd, pa float64
		hasPrev := prev != nil && prev.MainOdds != nil
		if hasPrev {
			ph, pd, pa = prev.MainOdds.Home, prev.MainOdds.Draw, prev.MainOdds.Away
		}
		sb.WriteString("\n🎯 <b>ضریب‌های اصلی (1X2)</b>\n")
		fmt.Fprintf(&sb, "🔵 خانه: <b>%s</b>%s\n", fmtOdds(o.Home), trend(o.Home, ph, hasPrev))
		fmt.Fprintf(&sb, "⚪ مساوی: <b>%s</b>%s\n", fmtOdds(o.Draw), trend(o.Draw, pd, hasPrev))
		fmt.Fprintf(&sb, "🔴 مهمان: <b>%s</b>%s\n", fmtOdds(o.Away), trend(o.Away, pa, hasPrev))
	}
	if d.Locked {
		sb.WriteString("\n🔒 شرط‌بندی این بازی موقتاً بسته است\n")
	}
	switch mode {
	case modeTracking:
		note := strings.ReplaceAll(b.cfg.Texts["tracking_note"], "{sec}", strconv.Itoa(int(trackInterval/time.Second)))
		sb.WriteString("\n" + note + "\n")
	case modeEnded:
		sb.WriteString("\n" + b.cfg.Texts["tracking_done"] + "\n")
	}
	if d.Status == model.StatusFinished {
		sb.WriteString("\n" + b.cfg.Texts["finished_note"] + "\n")
	}
	if !now.IsZero() {
		fmt.Fprintf(&sb, "🔄 آخرین بروزرسانی: %s\n", now.In(b.loc).Format("15:04:05"))
	}
	sb.WriteString("\n<i>" + esc(b.cfg.Texts["disclaimer"]) + "</i>")

	marketsBtn := btn(fmt.Sprintf("%s (%d)", b.btnText("all_markets"), len(d.Markets)), "mk:"+idStr+":0")
	var rows [][]InlineKeyboardButton
	if mode == modeTracking {
		rows = append(rows,
			[]InlineKeyboardButton{btn(b.btnText("track_stop"), "ts:"+idStr)},
			[]InlineKeyboardButton{marketsBtn, b.home()},
		)
	} else {
		rows = append(rows, []InlineKeyboardButton{marketsBtn})
		if d.Status == model.StatusLive {
			rows = append(rows, []InlineKeyboardButton{btn(b.btnText("track_on"), "tr:"+idStr)})
		}
		rows = append(rows, []InlineKeyboardButton{btn(b.btnText("refresh"), "ev:"+idStr), b.home()})
	}
	return screen{text: sb.String(), kb: markup(rows...)}
}

// marketsScreen: "mk:<eid>:<page>" lists every market of the event as a button.
func (b *Bot) marketsScreen(ctx context.Context, arg string) screen {
	eidPart, pagePart, _ := strings.Cut(arg, ":")
	eid, ok := parseInt64(eidPart)
	if !ok {
		return b.menuScreen()
	}
	page, err := strconv.Atoi(pagePart)
	if err != nil {
		page = 0
	}
	d, err := b.game(ctx, eid)
	if err != nil {
		log.Printf("bot: markets %d: %v", eid, err)
		return b.errorScreen()
	}
	return b.marketsListView(d, page)
}

func (b *Bot) marketsListView(d model.EventDetail, page int) screen {
	eid := d.ID
	back := btn(b.btnText("back_event"), eventData(eid))
	if len(d.Markets) == 0 {
		return b.emptyScreen(b.cfg.Texts["markets_title"], back)
	}
	pages := pageCount(len(d.Markets), marketsPageSize)
	page = clampPage(page, pages)
	start, end := pageBounds(page, marketsPageSize, len(d.Markets))

	items := make([]InlineKeyboardButton, 0, end-start)
	for _, m := range d.Markets[start:end] {
		icon := "🟦"
		if m.Locked {
			icon = "🔒"
		}
		label := fmt.Sprintf("%s %s (%d)", icon, truncate(m.Name, 40), len(m.Outcomes))
		items = append(items, btn(label, fmt.Sprintf("mo:%d:%d:0", eid, m.ID)))
	}
	rows := grid(items, 1)
	rows = append(rows, b.pageNav(page, pages, func(p int) string {
		return fmt.Sprintf("mk:%d:%d", eid, p)
	}))
	rows = append(rows, []InlineKeyboardButton{back, b.home()})

	text := fmt.Sprintf("%s\n⚔️ <b>%s</b> vs <b>%s</b>\n📄 <b>%d</b> بازار · صفحه <b>%d</b> از <b>%d</b>\n\nبازار مورد نظر را انتخاب کنید 👇",
		b.cfg.Texts["markets_title"], esc(d.Home), esc(d.Away), len(d.Markets), page+1, pages)
	return screen{text: text, kb: markup(rows...)}
}

// marketScreen: "mo:<eid>:<marketID>:<page>" shows every outcome of one market as a button with odds.
func (b *Bot) marketScreen(ctx context.Context, arg string) screen {
	parts := strings.Split(arg, ":")
	if len(parts) < 2 {
		return b.menuScreen()
	}
	eid, ok1 := parseInt64(parts[0])
	mid, ok2 := parseInt64(parts[1])
	if !ok1 || !ok2 {
		return b.menuScreen()
	}
	page := 0
	if len(parts) > 2 {
		if p, err := strconv.Atoi(parts[2]); err == nil {
			page = p
		}
	}
	d, err := b.game(ctx, eid)
	if err != nil {
		log.Printf("bot: market %d/%d: %v", eid, mid, err)
		return b.errorScreen()
	}
	return b.marketView(d, mid, page)
}

func (b *Bot) marketView(d model.EventDetail, mid int64, page int) screen {
	eid := d.ID
	back := btn(b.btnText("back_markets"), fmt.Sprintf("mk:%d:0", eid))
	m, ok := findMarket(d, mid)
	if !ok || len(m.Outcomes) == 0 {
		return b.emptyScreen(b.cfg.Texts["markets_title"], back)
	}

	pages := pageCount(len(m.Outcomes), outcomesPageSize)
	page = clampPage(page, pages)
	start, end := pageBounds(page, outcomesPageSize, len(m.Outcomes))

	items := make([]InlineKeyboardButton, 0, end-start)
	for _, o := range m.Outcomes[start:end] {
		items = append(items, btn(outcomeLabel(o, m.Locked), fmt.Sprintf("o:%d:%d:%d", eid, mid, o.ID)))
	}
	rows := grid(items, outcomeCols)
	rows = append(rows, b.pageNav(page, pages, func(p int) string {
		return fmt.Sprintf("mo:%d:%d:%d", eid, mid, p)
	}))
	rows = append(rows,
		[]InlineKeyboardButton{back, btn(b.btnText("back_event"), eventData(eid))},
		[]InlineKeyboardButton{b.home()},
	)

	var sb strings.Builder
	fmt.Fprintf(&sb, "📊 <b>%s</b>\n", esc(m.Name))
	fmt.Fprintf(&sb, "⚔️ %s vs %s\n", esc(d.Home), esc(d.Away))
	if m.Locked {
		sb.WriteString("🔒 <b>این بازار موقتاً بسته است</b>\n")
	}
	fmt.Fprintf(&sb, "📄 صفحه <b>%d</b> از <b>%d</b> · %d گزینه\n\n", page+1, pages, len(m.Outcomes))
	for _, o := range m.Outcomes[start:end] {
		fmt.Fprintf(&sb, "%s %s: <b>%s</b>\n", oddsIcon(o.Odds, m.Locked || o.Locked), esc(o.Name), fmtOdds(o.Odds))
	}
	sb.WriteString("\n<i>" + esc(b.cfg.Texts["disclaimer"]) + "</i>")
	return screen{text: sb.String(), kb: markup(rows...)}
}

// ---- results ----

func (b *Bot) resultSportsScreen(ctx context.Context) screen {
	from, to := resultWindow()
	sports, err := b.src.GetResultSports(ctx, from, to)
	if err != nil {
		log.Printf("bot: result sports: %v", err)
		return b.errorScreen()
	}
	if len(sports) == 0 {
		return b.emptyScreen(b.cfg.Texts["results_title"])
	}
	items := make([]InlineKeyboardButton, 0, len(sports))
	for _, s := range sports {
		items = append(items, btn(truncate("🏅 "+s.Name, 28), "rs:"+strconv.Itoa(s.ID)))
	}
	rows := append(grid(items, 2), []InlineKeyboardButton{b.home()})
	return screen{text: b.cfg.Texts["results_title"] + "\n\nرشته مورد نظر را انتخاب کنید 👇", kb: markup(rows...)}
}

func (b *Bot) resultChampsScreen(ctx context.Context, arg string) screen {
	sportID, err := strconv.Atoi(arg)
	if err != nil {
		return b.menuScreen()
	}
	from, to := resultWindow()
	champs, err := b.src.GetResultChamps(ctx, []int{sportID}, from, to)
	if err != nil {
		log.Printf("bot: result champs: %v", err)
		return b.errorScreen()
	}
	back := btn(b.btnText("back_results"), "results")
	if len(champs) == 0 {
		return b.emptyScreen(b.cfg.Texts["results_champs_title"], back)
	}
	sort.SliceStable(champs, func(i, j int) bool { return champs[i].GamesCount > champs[j].GamesCount })
	if len(champs) > champLimit {
		champs = champs[:champLimit]
	}
	items := make([]InlineKeyboardButton, 0, len(champs))
	for _, c := range champs {
		label := truncate(fmt.Sprintf("🏆 %s (%d)", c.Name, c.GamesCount), 60)
		items = append(items, btn(label, "rc:"+strconv.Itoa(c.ID)))
	}
	rows := append(grid(items, 1), []InlineKeyboardButton{back, b.home()})
	return screen{text: b.cfg.Texts["results_champs_title"] + "\n\nلیگ مورد نظر را انتخاب کنید 👇", kb: markup(rows...)}
}

func (b *Bot) resultGamesScreen(ctx context.Context, arg string) screen {
	champID, err := strconv.Atoi(arg)
	if err != nil {
		return b.menuScreen()
	}
	from, to := resultWindow()
	games, err := b.src.GetResultGames(ctx, champID, from, to)
	if err != nil {
		log.Printf("bot: result games: %v", err)
		return b.errorScreen()
	}
	back := btn(b.btnText("back_results"), "results")
	if len(games) == 0 {
		return b.emptyScreen(b.cfg.Texts["results_title"], back)
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "🔵 <b>%s</b>\n\n", esc(games[0].ChampName))
	n := min(len(games), resultGamesLimit)
	for _, g := range games[:n] {
		fmt.Fprintf(&sb, "⚔️ <b>%s</b> - <b>%s</b>\n", esc(g.Home), esc(g.Away))
		fmt.Fprintf(&sb, "✅ %s\n\n", esc(oneLine(g.Score)))
	}
	if len(games) > n {
		fmt.Fprintf(&sb, "… و %d نتیجه دیگر", len(games)-n)
	}
	return screen{text: sb.String(), kb: markup([]InlineKeyboardButton{back, b.home()})}
}

// ---- rules ----

func (b *Bot) rulesScreen(ctx context.Context) screen {
	chapters, err := b.src.GetRulesMenu(ctx)
	if err != nil {
		log.Printf("bot: rules menu: %v", err)
		return b.errorScreen()
	}
	if len(chapters) == 0 {
		return b.emptyScreen(b.cfg.Texts["rules_title"])
	}
	if len(chapters) > rulesLimit {
		chapters = chapters[:rulesLimit]
	}
	items := make([]InlineKeyboardButton, 0, len(chapters))
	for _, c := range chapters {
		items = append(items, btn(truncate("📘 "+c.Title, 60), "ru:"+strconv.Itoa(c.ID)))
	}
	rows := append(grid(items, 1), []InlineKeyboardButton{b.home()})
	return screen{text: b.cfg.Texts["rules_title"] + "\n\nبخش مورد نظر را انتخاب کنید 👇", kb: markup(rows...)}
}

func (b *Bot) ruleScreen(ctx context.Context, arg string) screen {
	id, err := strconv.Atoi(arg)
	if err != nil {
		return b.menuScreen()
	}
	ch, err := b.src.GetRuleChapter(ctx, id)
	if err != nil {
		log.Printf("bot: rule %d: %v", id, err)
		return b.errorScreen()
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "📘 <b>%s</b>\n\n", esc(ch.Title))
	if body := plainText(ch.Description); body != "" {
		sb.WriteString(esc(body) + "\n\n")
	}
	for _, s := range ch.Subsections {
		fmt.Fprintf(&sb, "🔸 <b>%s</b>\n", esc(s.Title))
		if body := plainText(s.Description); body != "" {
			sb.WriteString(esc(body) + "\n")
		}
		sb.WriteString("\n")
	}
	kb := markup([]InlineKeyboardButton{btn(b.btnText("back_rules"), "rules"), b.home()})
	return screen{text: sb.String(), kb: kb}
}

// ---- data access with short caches ----

// game returns event details, served from a short cache when fresh enough.
func (b *Bot) game(ctx context.Context, id int64) (model.EventDetail, error) {
	b.mu.Lock()
	c, ok := b.games[id]
	b.mu.Unlock()
	if ok && time.Since(c.at) < gameTTL {
		return c.d, nil
	}
	d, err := b.src.GetGame(ctx, id)
	if err != nil {
		// in-play games are not in the line feed: try the live feed
		d, err = b.src.GetLiveGame(ctx, id)
		if err != nil {
			return model.EventDetail{}, err
		}
	}
	b.storeGame(id, d)
	return d, nil
}

// fetchFresh bypasses the cache; used by live tracking. Live feed first.
func (b *Bot) fetchFresh(ctx context.Context, id int64) (model.EventDetail, error) {
	d, err := b.src.GetLiveGame(ctx, id)
	if err != nil {
		d, err = b.src.GetGame(ctx, id)
	}
	if err != nil {
		return model.EventDetail{}, err
	}
	b.storeGame(id, d)
	return d, nil
}

func (b *Bot) storeGame(id int64, d model.EventDetail) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.games) > gameCacheMax {
		b.games = make(map[int64]cachedGame)
	}
	b.games[id] = cachedGame{at: time.Now(), d: d}
}

// ---- formatting and paging helpers ----

// resultWindow returns the exact 24-hour window the results endpoints require.
func resultWindow() (from, to int64) {
	to = time.Now().Truncate(time.Minute).Add(time.Minute).Unix()
	return to - secondsPerDay, to
}

func esc(s string) string {
	return html.EscapeString(s)
}

func parseInt64(s string) (int64, bool) {
	v, err := strconv.ParseInt(s, 10, 64)
	return v, err == nil
}

func pageCount(n, size int) int {
	return (n + size - 1) / size
}

func pageBounds(page, size, n int) (int, int) {
	start := page * size
	return start, min(start+size, n)
}

func clampPage(page, pages int) int {
	return min(max(page, 0), pages-1)
}

func findMarket(d model.EventDetail, id int64) (model.Market, bool) {
	for _, m := range d.Markets {
		if m.ID == id {
			return m, true
		}
	}
	return model.Market{}, false
}

func findOutcome(m model.Market, id int64) (model.Outcome, bool) {
	for _, o := range m.Outcomes {
		if o.ID == id {
			return o, true
		}
	}
	return model.Outcome{}, false
}

// oddsIcon is the colored marker shown next to odds.
func oddsIcon(odds float64, locked bool) string {
	switch {
	case locked:
		return "🔒"
	case odds <= 0:
		return "⚪"
	case odds < 2:
		return "🟢"
	case odds < 4:
		return "🔵"
	default:
		return "🟠"
	}
}

// outcomeLabel is the text of an outcome button: icon, name and odds.
func outcomeLabel(o model.Outcome, marketLocked bool) string {
	if marketLocked || o.Locked {
		return "🔒 " + truncate(o.Name, 14)
	}
	return fmt.Sprintf("%s %s · %s", oddsIcon(o.Odds, false), truncate(o.Name, 14), fmtOdds(o.Odds))
}

func liveLabel(e model.Event) string {
	mid := " vs "
	if e.Score != nil {
		mid = fmt.Sprintf(" %d-%d ", e.Score["home"], e.Score["away"])
	}
	return truncate("🔴 "+e.Home+mid+e.Away, 60)
}

func upcomingLabel(e model.Event) string {
	return truncate("🟢 "+e.Home+" - "+e.Away, 60)
}

func trend(cur, old float64, hasPrev bool) string {
	if !hasPrev || old <= 0 || cur <= 0 || cur == old {
		return ""
	}
	if cur > old {
		return " ⬆️"
	}
	return " ⬇️"
}

func statusLabel(e model.Event) string {
	switch e.Status {
	case model.StatusLive:
		return "🔴 در حال بازی" + scoreText(e)
	case model.StatusFinished:
		return "✅ پایان یافته" + scoreText(e)
	default:
		return "⏳ قبل از شروع"
	}
}

func scoreText(e model.Event) string {
	if e.Score == nil {
		return ""
	}
	return fmt.Sprintf(" — <b>%d : %d</b>", e.Score["home"], e.Score["away"])
}

func fmtOdds(v float64) string {
	if v <= 0 {
		return "-"
	}
	return strconv.FormatFloat(v, 'f', 2, 64)
}

// oneLine joins a multi-line result text into a single readable line.
func oneLine(s string) string {
	var parts []string
	for _, p := range strings.Split(s, "\n") {
		if p = strings.TrimSpace(p); p != "" {
			parts = append(parts, p)
		}
	}
	return strings.Join(parts, " · ")
}

// plainText turns the HTML of a rules chapter into readable plain text.
func plainText(markupText string) string {
	t := brPattern.ReplaceAllString(markupText, "\n")
	t = tagPattern.ReplaceAllString(t, " ")
	t = html.UnescapeString(t)
	var lines []string
	for _, l := range strings.Split(t, "\n") {
		if l = strings.Join(strings.Fields(l), " "); l != "" {
			lines = append(lines, l)
		}
	}
	return strings.Join(lines, "\n")
}

// truncate shortens s to n runes, adding an ellipsis when cut.
func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// clip keeps a message under Telegram's 4096-character limit. It cuts at a
// line break so an HTML tag is never split in half.
func clip(s string) string {
	r := []rune(s)
	if len(r) <= maxMessageRunes {
		return s
	}
	cut := string(r[:maxMessageRunes])
	if i := strings.LastIndex(cut, "\n"); i > 0 {
		cut = cut[:i]
	}
	return cut + "\n…"
}
