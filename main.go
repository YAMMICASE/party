package main

import (
	"embed"
	"encoding/json"
	"io/fs"
	"log"
	"math"
	"math/rand"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

//go:embed static
var staticFiles embed.FS

const (
	PlayerRadius = 17.0
	Speed        = 230.0
	TickRate     = 30
	TopMargin    = 90.0
)

var serverPort = "8080"

// MediaDir — единая папка для всех сохраняемых файлов (записи и т. д.).
// По умолчанию «mediastorage» в каталоге приложения, можно задать через MEDIA_DIR.
var MediaDir = "mediastorage"

func initMediaDir() {
	if v := os.Getenv("MEDIA_DIR"); v != "" {
		MediaDir = v
	}
	abs, err := filepath.Abs(MediaDir)
	if err != nil {
		log.Fatal(err)
	}
	MediaDir = abs
	if err := os.MkdirAll(MediaDir, 0o755); err != nil {
		log.Fatalf("не удалось создать папку %s: %v", MediaDir, err)
	}
	log.Printf("Медиа-хранилище: %s", MediaDir)
}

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

type Screen struct {
	Rect
	On           bool   `json:"on"`
	StreamerID   string `json:"streamerId"`
	StreamerName string `json:"streamerName"`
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
		Screen:     Screen{Rect: Rect{X: 580, Y: 15, W: 440, H: 210}, On: false},
		Tree:       Circle{X: 1360, Y: 360, R: 84},
		Table:      Rect{X: 50, Y: 400, W: 380, H: 150},
		DanceFloor: Rect{X: 560, Y: 460, W: 480, H: 480},
	}
}

// ---------- Игроки ----------

type Input struct {
	Up    bool `json:"up"`
	Down  bool `json:"down"`
	Left  bool `json:"left"`
	Right bool `json:"right"`
}

type Player struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	Color     string  `json:"color"`
	X         float64 `json:"x"`
	Y         float64 `json:"y"`
	Dir       int     `json:"dir"`
	Moving    bool    `json:"moving"`
	Action    string  `json:"action"`
	ActionEnd int64   `json:"-"`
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

// ---------- Сообщения ----------

type InMsg struct {
	Type     string `json:"type"`
	Name     string `json:"name"`
	Action   string `json:"action"`
	Observer bool   `json:"observer"`
	Input
}

type WelcomeMsg struct {
	Type   string `json:"type"`
	ID     string `json:"id"`
	Layout Layout `json:"layout"`
}

type StateMsg struct {
	Type         string    `json:"type"`
	Players      []*Player `json:"players"`
	StreamerID   string    `json:"streamerId"`
	StreamerName string    `json:"streamerName"`
}

type ScreenStatusMsg struct {
	Type         string `json:"type"`
	Active       bool   `json:"active"`
	StreamerID   string `json:"streamerId"`
	StreamerName string `json:"streamerName"`
}

// ---------- Игра ----------

type Client struct {
	conn     *websocket.Conn
	send     chan []byte
	player   *Player
	observer bool // служебный клиент-«оператор» записи
	local    bool // соединение с этого же сервера (127.0.0.1)
}

type Game struct {
	mu           sync.Mutex
	clients      map[*Client]bool
	layout       Layout
	rects        []Rect
	guestN       int
	streamerID   string
	streamerName string

	rec  *Recording            // активная запись
	recs map[string]*Recording // записи, в которые ещё могут прийти куски
}

func NewGame() *Game {
	l := defaultLayout()
	g := &Game{clients: map[*Client]bool{}, layout: l, recs: map[string]*Recording{}}
	g.rects = []Rect{
		l.Table,
		{X: l.Screen.X, Y: l.Screen.Y, W: l.Screen.W, H: l.Screen.H + 28},
	}
	return g
}

func circleRect(cx, cy, r float64, o Rect) bool {
	nx := math.Max(o.X, math.Min(cx, o.X+o.W))
	ny := math.Max(o.Y, math.Min(cy, o.Y+o.H))
	return math.Hypot(cx-nx, cy-ny) < r
}

func (g *Game) free(x, y float64) bool {
	r := PlayerRadius
	l := g.layout
	if x < r || x > l.W-r || y < TopMargin || y > l.H-r {
		return false
	}
	for _, o := range g.rects {
		if circleRect(x, y, r, o) {
			return false
		}
	}
	if math.Hypot(x-l.Tree.X, y-l.Tree.Y) < l.Tree.R+r {
		return false
	}
	return true
}

func (g *Game) spawnPoint() (float64, float64) {
	for i := 0; i < 200; i++ {
		x := 680 + rand.Float64()*240
		y := 420 + rand.Float64()*100
		if g.free(x, y) {
			return x, y
		}
	}
	return 800, 480
}

func (g *Game) step(p *Player, dt float64, nowMs int64) {
	dx, dy := 0.0, 0.0
	if p.input.Left {
		dx--
	}
	if p.input.Right {
		dx++
	}
	if p.input.Up {
		dy--
	}
	if p.input.Down {
		dy++
	}
	if dx != 0 || dy != 0 {
		l := math.Hypot(dx, dy)
		dx, dy = dx/l, dy/l
		nx := p.X + dx*Speed*dt
		ny := p.Y + dy*Speed*dt
		if g.free(nx, p.Y) {
			p.X = nx
		}
		if g.free(p.X, ny) {
			p.Y = ny
		}
		if dx < 0 {
			p.Dir = -1
		} else if dx > 0 {
			p.Dir = 1
		}
		p.Moving = true
		if p.Action == "dance" {
			p.Action = ""
		}
	} else {
		p.Moving = false
	}
	if p.Action != "" && nowMs > p.ActionEnd {
		p.Action = ""
	}
}

func (g *Game) broadcast(msg []byte) {
	for c := range g.clients {
		select {
		case c.send <- msg:
		default:
		}
	}
}

func (g *Game) run() {
	ticker := time.NewTicker(time.Second / TickRate)
	last := time.Now()
	for now := range ticker.C {
		dt := now.Sub(last).Seconds()
		last = now
		nowMs := now.UnixMilli()

		g.mu.Lock()
		players := make([]*Player, 0, len(g.clients))
		for c := range g.clients {
			if c.player == nil {
				continue
			}
			g.step(c.player, dt, nowMs)
			players = append(players, c.player)
		}
		msg, _ := json.Marshal(StateMsg{
			Type:         "state",
			Players:      players,
			StreamerID:   g.streamerID,
			StreamerName: g.streamerName,
		})
		g.broadcast(msg)
		g.mu.Unlock()
	}
}

// ---------- WebSocket ----------

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

func isLoopback(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (g *Game) handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	c := &Client{conn: conn, send: make(chan []byte, 256), local: isLoopback(r)}
	go c.writePump()
	g.readPump(c)
}

func main() {
	initMediaDir()

	game := NewGame()
	go game.run()

	sub, _ := fs.Sub(staticFiles, "static")
	http.Handle("/", http.FileServer(http.FS(sub)))
	http.HandleFunc("/ws", game.handleWS)
	http.HandleFunc("/api/rec/chunk", game.handleRecChunk)
	http.HandleFunc("/api/rec/done", game.handleRecDone)
	http.HandleFunc("/api/rec/list", game.handleRecList)
	http.HandleFunc("/api/rec/download", game.handleRecDownload)

	if p := os.Getenv("PORT"); p != "" {
		serverPort = p
	}
	log.Printf("Корпоратив запущен: http://localhost:%s", serverPort)
	log.Fatal(http.ListenAndServe(":"+serverPort, nil))
}
