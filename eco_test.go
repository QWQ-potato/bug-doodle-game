package main

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

func TestEcoDefaultsFromOldConfig(t *testing.T) {
	// 旧 config 里完全没有 eco_ 开头的字段，也要能用默认值
	var cfg Config
	if err := json.Unmarshal([]byte(`{"room_id":1,"rules":{"bugs_per_gift":1}}`), &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Rules.normalizeEco()
	fc := cfg.Rules.ecoFrontConfig()
	if fc["enabled"] != true || fc["daySec"] != 300 || fc["nightSec"] != 120 || fc["giftFoodChance"] != 0.35 || fc["bestieBonds"] != 3 {
		t.Fatalf("unexpected defaults: %v", fc)
	}
}

func TestEcoConfigOverrides(t *testing.T) {
	var cfg Config
	raw := `{"rules":{"eco":true,"eco_day_night":false,"eco_day_sec":10,"eco_gift_food_chance":0,"eco_food_max":-1,"eco_feed_words":["吃饭"]}}`
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Rules.normalizeEco()
	fc := cfg.Rules.ecoFrontConfig()
	if fc["dayNight"] != false || fc["daySec"] != 30 || fc["giftFoodChance"] != 0.0 || fc["foodMax"] != 0 {
		t.Fatalf("overrides not applied: %v", fc)
	}
	if got := cfg.Rules.ecoMatch("大家吃饭啦"); got != "feed" {
		t.Fatalf("custom feed word: got %q", got)
	}
	if got := cfg.Rules.ecoMatch("投喂"); got != "" {
		t.Fatalf("default feed word should be replaced, got %q", got)
	}
}

func TestEcoMatch(t *testing.T) {
	var r EcoRules
	r.normalizeEco()
	cases := map[string]string{
		"主播晚安~":   "sleep",
		"投喂一下小虫子": "feed",
		"早安呀":     "wake",
		"摸摸狗狗":    "pet",
		"开派对!!":   "party",
		"哈哈哈":     "",
		"":        "",
	}
	for in, want := range cases {
		if got := r.ecoMatch(in); got != want {
			t.Errorf("ecoMatch(%q) = %q, want %q", in, got, want)
		}
	}
	off := false
	r.EcoDanmaku = &off
	if r.ecoMatch("晚安") != "" {
		t.Error("eco_danmaku=false should disable matching")
	}
	r.EcoDanmaku = nil
	r.Eco = &off
	if r.ecoMatch("晚安") != "" {
		t.Error("eco=false should disable matching")
	}
}

func TestEcoLimiter(t *testing.T) {
	l := newEcoLimiter()
	now := time.Unix(1000, 0)
	g, u := 20*time.Second, 60*time.Second
	if !l.allow("feed", "a", now, g, u) {
		t.Fatal("first should pass")
	}
	if l.allow("feed", "b", now.Add(5*time.Second), g, u) {
		t.Fatal("same action within global cooldown should be blocked")
	}
	if l.allow("sleep", "a", now.Add(5*time.Second), g, u) {
		t.Fatal("same user within user cooldown should be blocked")
	}
	if !l.allow("sleep", "b", now.Add(5*time.Second), g, u) {
		t.Fatal("other action by other user should pass")
	}
	if !l.allow("feed", "c", now.Add(21*time.Second), g, u) {
		t.Fatal("after global cooldown should pass")
	}
	if !l.allow("pet", "a", now.Add(61*time.Second), g, u) {
		t.Fatal("after user cooldown should pass")
	}
}

func TestEcoConfigHandler(t *testing.T) {
	var r EcoRules
	r.normalizeEco()
	rec := httptest.NewRecorder()
	ecoConfigHandler(&r)(rec, httptest.NewRequest("GET", "/api/eco", nil))
	var got map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["enabled"] != true || got["daySec"].(float64) != 300 {
		t.Fatalf("unexpected body: %s", rec.Body.String())
	}
}

func TestShippedConfigParses(t *testing.T) {
	raw, err := os.ReadFile("config.json")
	if err != nil {
		t.Fatal(err)
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg.Rules.normalizeEco()
	if !cfg.Rules.ecoOn() || cfg.Rules.ecoMatch("晚安") != "sleep" {
		t.Fatal("shipped config should enable eco")
	}
}

func TestChristmasMode(t *testing.T) {
	cases := map[string]string{"": "auto", "auto": "auto", "ON": "on", " off ": "off", "maybe": "auto"}
	for in, want := range cases {
		r := EcoRules{Christmas: in}
		r.normalizeEco()
		if r.Christmas != want || r.ecoFrontConfig()["christmas"] != want {
			t.Errorf("christmas %q -> %q, want %q", in, r.Christmas, want)
		}
	}
}
