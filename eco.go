package main

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 小镇生态（设计见 docs/生态设计.md）：白天黑夜、零食、好朋友、稀有事件、弹幕互动。
// 这里只管 config.json 里的开关和弹幕关键词，画面上的互动都在 index.html 里。

// EcoRules 生态相关的配置，全部可以不写，不写就用默认值
type EcoRules struct {
	Eco                    *bool    `json:"eco"`                           // 总开关，默认开
	EcoDayNight            *bool    `json:"eco_day_night"`                 // 白天黑夜轮换，默认开
	EcoDaySec              int      `json:"eco_day_sec"`                   // 白天多少秒，默认 300
	EcoNightSec            int      `json:"eco_night_sec"`                 // 夜晚多少秒，默认 120
	EcoShowClock           *bool    `json:"eco_show_clock"`                // 右上角显示小太阳/小月亮，默认开
	EcoFoodMax             int      `json:"eco_food_max"`                  // 场上自己长出来的零食最多几个，默认 8
	EcoFoodGrowSec         int      `json:"eco_food_grow_sec"`             // 多少秒长一个零食，默认 30
	EcoGiftFoodChance      *float64 `json:"eco_gift_food_chance"`          // 送礼召唤时顺便掉零食的概率，默认 0.35
	EcoRareEvents          *bool    `json:"eco_rare_events"`               // 稀有事件（音乐会/篝火/巡游…），默认开
	EcoRareGapSec          int      `json:"eco_rare_gap_sec"`              // 两次稀有事件至少隔多少秒，默认 120
	EcoBestieBonds         int      `json:"eco_bestie_bonds"`              // 一起开心几次成为好朋友，默认 3
	EcoDanmaku             *bool    `json:"eco_danmaku"`                   // 弹幕关键词互动，默认开
	EcoDanmakuCooldownSec  int      `json:"eco_danmaku_cooldown_sec"`      // 同一种弹幕互动全场冷却，默认 20
	EcoDanmakuUserCooldown int      `json:"eco_danmaku_user_cooldown_sec"` // 同一个观众的冷却，默认 60
	EcoFeedWords           []string `json:"eco_feed_words"`
	EcoSleepWords          []string `json:"eco_sleep_words"`
	EcoWakeWords           []string `json:"eco_wake_words"`
	EcoPetWords            []string `json:"eco_pet_words"`
	EcoPartyWords          []string `json:"eco_party_words"`
	Christmas              string   `json:"christmas"` // 圣诞节特别版：auto（默认，只在 12 月 25 日当天）| on 一直开 | off 不开
}

func boolOr(p *bool, def bool) bool {
	if p == nil {
		return def
	}
	return *p
}

func (r *EcoRules) ecoOn() bool { return boolOr(r.Eco, true) }

// normalizeEco 把没写或写错的生态配置改成默认值（旧 config 不用改也能用）
func (r *EcoRules) normalizeEco() {
	if r.EcoDaySec <= 0 {
		r.EcoDaySec = 300
	} else if r.EcoDaySec < 30 {
		r.EcoDaySec = 30
	}
	if r.EcoNightSec <= 0 {
		r.EcoNightSec = 120
	} else if r.EcoNightSec < 20 {
		r.EcoNightSec = 20
	}
	if r.EcoFoodMax < 0 {
		r.EcoFoodMax = 0
	} else if r.EcoFoodMax == 0 {
		r.EcoFoodMax = 8
	} else if r.EcoFoodMax > 20 {
		r.EcoFoodMax = 20
	}
	if r.EcoFoodGrowSec <= 0 {
		r.EcoFoodGrowSec = 30
	} else if r.EcoFoodGrowSec < 5 {
		r.EcoFoodGrowSec = 5
	}
	if r.EcoGiftFoodChance == nil {
		v := 0.35
		r.EcoGiftFoodChance = &v
	} else if *r.EcoGiftFoodChance < 0 {
		*r.EcoGiftFoodChance = 0
	} else if *r.EcoGiftFoodChance > 1 {
		*r.EcoGiftFoodChance = 1
	}
	if r.EcoRareGapSec <= 0 {
		r.EcoRareGapSec = 120
	} else if r.EcoRareGapSec < 30 {
		r.EcoRareGapSec = 30
	}
	if r.EcoBestieBonds <= 0 {
		r.EcoBestieBonds = 3
	}
	if r.EcoDanmakuCooldownSec <= 0 {
		r.EcoDanmakuCooldownSec = 20
	}
	if r.EcoDanmakuUserCooldown <= 0 {
		r.EcoDanmakuUserCooldown = 60
	}
	if r.EcoFeedWords == nil {
		r.EcoFeedWords = []string{"投喂", "喂食", "喂饭"}
	}
	if r.EcoSleepWords == nil {
		r.EcoSleepWords = []string{"晚安", "睡觉"}
	}
	if r.EcoWakeWords == nil {
		r.EcoWakeWords = []string{"早安", "起床"}
	}
	if r.EcoPetWords == nil {
		r.EcoPetWords = []string{"摸摸", "抱抱", "贴贴"}
	}
	if r.EcoPartyWords == nil {
		r.EcoPartyWords = []string{"开派对", "派对"}
	}
	switch c := strings.ToLower(strings.TrimSpace(r.Christmas)); c {
	case "on", "off":
		r.Christmas = c
	default:
		r.Christmas = "auto"
	}
}

// ecoFrontConfig 给画布 /api/eco 用的设置（字段名和 index.html 里的 ECO_DEFAULTS 对应）
func (r *EcoRules) ecoFrontConfig() map[string]any {
	return map[string]any{
		"enabled":        r.ecoOn(),
		"dayNight":       boolOr(r.EcoDayNight, true),
		"daySec":         r.EcoDaySec,
		"nightSec":       r.EcoNightSec,
		"showClock":      boolOr(r.EcoShowClock, true),
		"foodMax":        r.EcoFoodMax,
		"foodGrowSec":    r.EcoFoodGrowSec,
		"giftFoodChance": *r.EcoGiftFoodChance,
		"rareEvents":     boolOr(r.EcoRareEvents, true),
		"rareGapSec":     r.EcoRareGapSec,
		"bestieBonds":    r.EcoBestieBonds,
		"christmas":      r.Christmas,
	}
}

// ecoMatch 看这条弹幕是不是生态互动关键词，返回 feed | sleep | wake | pet | party，不是就返回 ""
func (r *EcoRules) ecoMatch(text string) string {
	text = strings.TrimSpace(text)
	if text == "" || !r.ecoOn() || !boolOr(r.EcoDanmaku, true) {
		return ""
	}
	groups := []struct {
		mode  string
		words []string
	}{
		{"feed", r.EcoFeedWords},
		{"sleep", r.EcoSleepWords},
		{"wake", r.EcoWakeWords},
		{"pet", r.EcoPetWords},
		{"party", r.EcoPartyWords},
	}
	for _, g := range groups {
		for _, w := range g.words {
			w = strings.TrimSpace(w)
			if w != "" && strings.Contains(text, w) {
				return g.mode
			}
		}
	}
	return ""
}

// ecoLimiter 弹幕互动的冷却：同一种互动全场冷却 + 同一个观众冷却，防止刷屏
type ecoLimiter struct {
	mu     sync.Mutex
	global map[string]time.Time
	user   map[string]time.Time
}

func newEcoLimiter() *ecoLimiter {
	return &ecoLimiter{global: map[string]time.Time{}, user: map[string]time.Time{}}
}

func (l *ecoLimiter) allow(mode, userKey string, now time.Time, globalCd, userCd time.Duration) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if t, ok := l.global[mode]; ok && now.Sub(t) < globalCd {
		return false
	}
	if userKey != "" {
		if t, ok := l.user[userKey]; ok && now.Sub(t) < userCd {
			return false
		}
	}
	l.global[mode] = now
	if userKey != "" {
		l.user[userKey] = now
		if len(l.user) > 5000 {
			for k, t := range l.user {
				if now.Sub(t) > userCd {
					delete(l.user, k)
				}
			}
		}
	}
	return true
}

var ecoDanmakuLimiter = newEcoLimiter()

// handleEcoDanmaku 收到弹幕时调用：是关键词且没在冷却，就推送给画布
func handleEcoDanmaku(r *EcoRules, hub *WSHub, uname string, uid int, text string) bool {
	mode := r.ecoMatch(text)
	if mode == "" {
		return false
	}
	key := uname
	if uid > 0 {
		key = "uid:" + strconv.Itoa(uid)
	}
	if !ecoDanmakuLimiter.allow(mode, key, time.Now(),
		time.Duration(r.EcoDanmakuCooldownSec)*time.Second,
		time.Duration(r.EcoDanmakuUserCooldown)*time.Second) {
		return false
	}
	hub.Broadcast(GameEvent{Type: "eco", Mode: mode, User: uname, UID: uid})
	return true
}

func ecoConfigHandler(r *EcoRules) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(r.ecoFrontConfig())
	}
}
