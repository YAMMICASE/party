package main

import (
	"encoding/json"
	"math"
	"math/rand/v2"
	"slices"
	"sync"
	"time"
)

const (
	playerRadius = 17.0
	playerSpeed  = 230.0
	tickRate     = 30
	topMargin    = 90.0 // верхняя граница, выше которой ходить нельзя
	screenStand  = 28.0 // высота подставки экрана — тоже препятствие
)

// ---------- Локация ----------

type Rect struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
	W float64 `json:"w"`
	H float64 `json:"h"`
}

type Circle struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
	R float64 `json:"r"`
}

// Streamer — кто сейчас транслирует на экран (пусто, если никто).
type Streamer struct {
	StreamerID   string `json:"streamerId"`
	StreamerName string `json:"streamerName"`
}

type Screen struct {
	Rect
	Streamer
	On bool `json:"on"`
}

type Layout struct {
	W          float64 `json:"w"`
	H          float64 `json:"h"`
	Stage      Rect    `json:"stage"`
	Screen     Screen  `json:"screen"`
	Tree       Circle  `json:"tree"`
	Table      Rect    `json:"table"`
	DanceFloor Rect    `json:"danceFloor"`
}

func defaultLayout() Layout {
	return Layout{
		W:          1600,
		H:          1000,
		Stage:      Rect{X: 480, Y: 100, W: 640, H: 308},
		Screen:     Screen{Rect: Rect{X: 580, Y: 15, W: 440, H: 210}},
		Tree:       Circle{X: 1360, Y: 360, R: 84},
		Table:      Rect{X: 50, Y: 400, W: 380, H: 150},
		DanceFloor: Rect{X: 560, Y: 460, W: 480, H: 480},
	}
}

func (o Rect) hitsCircle(cx, cy, r float64) bool {
	nx := math.Max(o.X, math.Min(cx, o.X+o.W))
	ny := math.Max(o.Y, math.Min(cy, o.Y+o.H))
	return math.Hypot(cx-nx, cy-ny) < r
}

// ---------- Игроки ----------

type Input struct {
	Up    bool `json:"up"`
	Down  bool `json:"down"`
	Left  bool `json:"left"`
	Right bool `json:"right"`
}

type Player struct {
	ID     string  `json:"id"`
	Name   string  `json:"name"`
	Color  string  `json:"color"`
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Dir    int     `json:"dir"`
	Moving bool    `json:"moving"`
	Action string  `json:"action"`

	actionEnd int64 // unix ms
	input     Input
}

var actionDur = map[string]time.Duration{
	"dance":     10 * time.Second,
	"sparkler":  7 * time.Second,
	"champagne": 4 * time.Second,
}

var palette = []string{
	"#ff8fab", "#ffd166", "#8ecae6", "#b5e48c", "#cdb4db",
	"#f4a261", "#90e0ef", "#ffadad", "#caffbf", "#bdb2ff",
}

// toggleAction включает действие, а повторное нажатие — выключает.
func (p *Player) toggleAction(a string) {
	d, ok := actionDur[a]
	if !ok {
		return
	}
	if p.Action == a {
		p.Action = ""
		return
	}
	p.Action = a
	p.actionEnd = time.Now().Add(d).UnixMilli()
}

func axis(neg, pos bool) float64 {
	v := 0.0
	if neg {
		v--
	}
	if pos {
		v++
	}
	return v
}

// ---------- Сообщения ----------

type inMsg struct {
	Type     string `json:"type"`
	Name     string `json:"name"`
	Action   string `json:"action"`
	Observer bool   `json:"observer"`
	Input
}

type welcomeMsg struct {
	Type   string `json:"type"`
	ID     string `json:"id"`
	Layout Layout `json:"layout"`
}

type stateMsg struct {
	Type    string    `json:"type"`
	Players []*Player `json:"players"`
	Streamer
}

type screenStatusMsg struct {
	Type   string `json:"type"`
	Active bool   `json:"active"`
	Streamer
}

// mustJSON — все сериализуемые типы наши и всегда валидны.
func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// ---------- Игра ----------

// Game — общее состояние. Все поля защищены mu.
type Game struct {
	mu        sync.Mutex
	clients   map[*Client]struct{} // только вошедшие (игроки и наблюдатель)
	layout    Layout               // layout.Screen хранит и текущего вещающего
	obstacles []Rect
	guestN    int

	rec  *Recording            // активная запись
	recs map[string]*Recording // записи, в которые ещё могут прийти куски
}

func NewGame() *Game {
	l := defaultLayout()
	s := l.Screen.Rect
	s.H += screenStand
	return &Game{
		clients:   map[*Client]struct{}{},
		layout:    l,
		obstacles: []Rect{l.Table, s},
		recs:      map[string]*Recording{},
	}
}

func (g *Game) free(x, y float64) bool {
	const r = playerRadius
	l := &g.layout
	if x < r || x > l.W-r || y < topMargin || y > l.H-r {
		return false
	}
	if math.Hypot(x-l.Tree.X, y-l.Tree.Y) < l.Tree.R+r {
		return false
	}
	return !slices.ContainsFunc(g.obstacles, func(o Rect) bool { return o.hitsCircle(x, y, r) })
}

// spawnPoint — случайная свободная точка перед танцполом.
func (g *Game) spawnPoint() (float64, float64) {
	f := g.layout.DanceFloor
	for range 200 {
		x, y := f.X+120+rand.Float64()*240, f.Y-40+rand.Float64()*100
		if g.free(x, y) {
			return x, y
		}
	}
	return f.X + f.W/2, f.Y + 20
}

func (g *Game) step(p *Player, dt float64, nowMs int64) {
	dx, dy := axis(p.input.Left, p.input.Right), axis(p.input.Up, p.input.Down)
	p.Moving = dx != 0 || dy != 0
	if p.Moving {
		k := playerSpeed * dt / math.Hypot(dx, dy)
		if nx := p.X + dx*k; g.free(nx, p.Y) {
			p.X = nx
		}
		if ny := p.Y + dy*k; g.free(p.X, ny) {
			p.Y = ny
		}
		if dx != 0 {
			p.Dir = int(dx)
		}
		if p.Action == "dance" {
			p.Action = ""
		}
	}
	if p.Action != "" && nowMs > p.actionEnd {
		p.Action = ""
	}
}

// broadcastExcept рассылает всем, кроме skip (nil — всем). Вызывать под g.mu.
func (g *Game) broadcastExcept(msg []byte, skip *Client) {
	for c := range g.clients {
		if c != skip {
			c.push(msg)
		}
	}
}

func (g *Game) broadcast(msg []byte) { g.broadcastExcept(msg, nil) }

// setStreamer назначает вещающего на экран; nil освобождает экран. Вызывать под g.mu.
func (g *Game) setStreamer(p *Player) {
	s := &g.layout.Screen
	s.On, s.Streamer = p != nil, Streamer{}
	if p != nil {
		s.Streamer = Streamer{StreamerID: p.ID, StreamerName: p.Name}
	}
	g.broadcast(mustJSON(screenStatusMsg{Type: "screen_status", Active: s.On, Streamer: s.Streamer}))
}

// humans — число живых игроков (без наблюдателя). Вызывать под g.mu.
func (g *Game) humans() int {
	n := 0
	for c := range g.clients {
		if c.player != nil {
			n++
		}
	}
	return n
}

func (g *Game) run() {
	ticker := time.NewTicker(time.Second / tickRate)
	defer ticker.Stop()
	last := time.Now()
	for now := range ticker.C {
		dt := now.Sub(last).Seconds()
		last = now

		g.mu.Lock()
		players := make([]*Player, 0, len(g.clients))
		for c := range g.clients {
			if c.player != nil {
				g.step(c.player, dt, now.UnixMilli())
				players = append(players, c.player)
			}
		}
		g.broadcast(mustJSON(stateMsg{Type: "state", Players: players, Streamer: g.layout.Screen.Streamer}))
		g.mu.Unlock()
	}
}
