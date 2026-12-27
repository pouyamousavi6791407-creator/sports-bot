package bot

import (
	"strings"
	"testing"
	"time"

	"xbet-api/internal/model"
)

func TestSearchMatchesFootballTitles(t *testing.T) {
	ev := model.Event{LeagueName: "Esports. EA SPORTS FC 26", Home: "Team Liquid", Away: "FaZe"}
	for _, q := range []string{"fc 26", "fc26", "FC-26", "ea sports", "EA FC"} {
		if !matches(ev, squash(q)) {
			t.Fatalf("query %q should match", q)
		}
	}
	if matches(ev, squash("pes")) {
		t.Fatal("pes must not match EA FC")
	}
	if matches(ev, "") {
		t.Fatal("an empty query must match nothing")
	}
}

func TestSearchMatchesMortalKombat(t *testing.T) {
	ev := model.Event{LeagueName: "Esports. Mortal Kombat 1", Home: "A", Away: "B"}
	if !matches(ev, squash("mortal kombat")) {
		t.Fatal("'mortal kombat' should match Mortal Kombat 1")
	}
}

func TestSearchResultsShowOddsAndButtons(t *testing.T) {
	b := testBot(t)
	evs := []model.Event{
		{ID: 1, LeagueName: "EA FC 26", Home: "A", Away: "B", Status: model.StatusLive,
			MainOdds: &model.Odds{Home: 1.85, Draw: 3.4, Away: 4.2}, StartTime: time.Now()},
		{ID: 2, LeagueName: "EA FC 26", Home: "C", Away: "D", Status: model.StatusPrematch,
			StartTime: time.Now()},
	}
	s := b.searchResultsView("fc 26", evs, false)
	if !strings.Contains(s.text, "1.85") {
		t.Fatal("result text must show the 1X2 odds")
	}
	if !strings.Contains(s.text, "ضریب در دسترس نیست") {
		t.Fatal("results without odds must say so")
	}
	cbs := callbacks(s.kb)
	if !contains(cbs, "ev:1") || !contains(cbs, "ev:2") || !contains(cbs, "search") {
		t.Fatalf("missing result or search-again buttons: %v", cbs)
	}
}

func TestMainMenuHasSearch(t *testing.T) {
	cfg := mustConfig(t)
	b := &Bot{cfg: cfg}
	if !contains(callbacks(b.menuScreen().kb), "search") {
		t.Fatal("main menu must have the search button")
	}
}
