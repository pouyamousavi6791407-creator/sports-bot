package bot

import (
	_ "embed"
	"encoding/json"
	"fmt"
)

//go:embed menus.json
var menusJSON []byte

// requiredTexts are the keys every menus.json must define.
var requiredTexts = []string{
	"welcome", "help", "error", "empty", "disclaimer",
	"live_title", "sports_title", "upcoming_title",
	"results_title", "results_champs_title", "rules_title", "markets_title",
	"tracking_note", "tracking_done", "finished_note", "not_live", "track_limit",
	"toast_locked", "toast_error", "toast_missing",
	"search_prompt", "search_title", "search_empty", "search_trimmed",
}

// requiredButtons are the keys every menus.json must define under "buttons".
var requiredButtons = []string{
	"all_markets", "refresh", "track_on", "track_stop", "prev", "next",
	"back_event", "back_markets", "back_results", "back_rules", "back_sports",
	"search_again",
}

// Button is a button in the main menu or the home button, defined in menus.json.
type Button struct {
	Text string `json:"text"`
	Data string `json:"data"`
}

// Sport is one entry in the sports picker, defined in menus.json.
type Sport struct {
	ID   int    `json:"id"`
	Text string `json:"text"`
}

// Config holds every user-facing text, button label and menu layout.
// Edit menus.json to change the bot; no Go code change is needed.
type Config struct {
	Texts    map[string]string `json:"texts"`
	Buttons  map[string]string `json:"buttons"`
	MainMenu [][]Button        `json:"main_menu"`
	Sports   []Sport           `json:"sports"`
	Back     Button            `json:"back"`
	// SearchSports are the sport ids scanned for upcoming matches (esports by default).
	SearchSports []int `json:"search_sports"`
}

// LoadConfig parses and validates the embedded menus.json.
func LoadConfig() (*Config, error) {
	var c Config
	if err := json.Unmarshal(menusJSON, &c); err != nil {
		return nil, fmt.Errorf("menus.json: %w", err)
	}
	for _, k := range requiredTexts {
		if c.Texts[k] == "" {
			return nil, fmt.Errorf("menus.json: texts.%s is missing", k)
		}
	}
	for _, k := range requiredButtons {
		if c.Buttons[k] == "" {
			return nil, fmt.Errorf("menus.json: buttons.%s is missing", k)
		}
	}
	if c.Back.Text == "" || c.Back.Data == "" {
		return nil, fmt.Errorf("menus.json: back.text and back.data are required")
	}
	if len(c.SearchSports) == 0 {
		return nil, fmt.Errorf("menus.json: search_sports is empty")
	}
	if len(c.MainMenu) == 0 {
		return nil, fmt.Errorf("menus.json: main_menu is empty")
	}
	return &c, nil
}

// sportText returns the display label for a sport id, or "" if unknown.
func (c *Config) sportText(id int) string {
	for _, s := range c.Sports {
		if s.ID == id {
			return s.Text
		}
	}
	return ""
}
