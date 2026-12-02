package main

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

const (
	pongWait    = 60 * time.Second
	pingPeriod  = 30 * time.Second
	writeWait   = 5 * time.Second
	maxMsgSize  = 2 << 20 // кадры веб-камеры
	maxNameLen  = 16
	sendBufSize = 256

	tagAudio = 0x01
	tagVideo = 0x02
)

type Client struct {
	conn     *websocket.Conn
	send     chan []byte
	player   *Player
	observer bool // служебный клиент записи (headless-браузер)
	local    bool // подключение с 127.0.0.1
}

// push не блокирует: медленный клиент просто пропускает сообщения.
func (c *Client) push(msg []byte) {
	select {
	case c.send <- msg:
	default:
	}
}

var upgrader = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

func isLoopback(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	ip := net.ParseIP(host)
	return err == nil && ip != nil && ip.IsLoopback()
}

func (g *Game) handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	c := &Client{conn: conn, send: make(chan []byte, sendBufSize), local: isLoopback(r)}
	go c.writePump()
	g.readPump(c)
}

func (g *Game) readPump(c *Client) {
	defer g.disconnect(c)
	c.conn.SetReadLimit(maxMsgSize)
	c.conn.SetReadDeadline(time.Now().Add(pongWait))
	c.conn.SetPongHandler(func(string) error {
		return c.conn.SetReadDeadline(time.Now().Add(pongWait))
	})

	for {
		kind, data, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		var m inMsg
		g.mu.Lock()
		if kind == websocket.BinaryMessage {
			g.relayMedia(c, data)
		} else if json.Unmarshal(data, &m) == nil {
			g.handleMsg(c, m)
		}
		g.mu.Unlock()
	}
}

func (g *Game) disconnect(c *Client) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.clients, c)
	if c.player != nil && g.layout.Screen.StreamerID == c.player.ID {
		g.setStreamer(nil)
	}
	// Все игроки вышли или упал наблюдатель — останавливаем запись
	if g.rec != nil && (c.observer || g.humans() == 0) {
		g.finishRecording()
	}
	close(c.send) // writePump отправит Close и закроет соединение
}

// relayMedia пересылает [tag][payload] остальным как [tag][len(id)][id][payload].
// Видео принимается только от текущего вещающего. Вызывать под g.mu.
func (g *Game) relayMedia(c *Client, data []byte) {
	p := c.player
	if p == nil || len(data) < 2 || (data[0] != tagAudio && data[0] != tagVideo) {
		return
	}
	if data[0] == tagVideo && g.layout.Screen.StreamerID != p.ID {
		return
	}
	packet := make([]byte, 0, len(data)+1+len(p.ID))
	packet = append(packet, data[0], byte(len(p.ID)))
	packet = append(packet, p.ID...)
	packet = append(packet, data[1:]...)
	g.broadcastExcept(packet, c)
}

// Вызывать под g.mu.
func (g *Game) handleMsg(c *Client, m inMsg) {
	if m.Type == "join" {
		g.join(c, m)
		return
	}
	p := c.player
	if p == nil {
		return
	}
	switch m.Type {
	case "input":
		p.input = m.Input
	case "action":
		p.toggleAction(m.Action)
	case "start_screen":
		if id := g.layout.Screen.StreamerID; id == "" || id == p.ID {
			g.setStreamer(p)
		}
	case "stop_screen":
		if g.layout.Screen.StreamerID == p.ID {
			g.setStreamer(nil)
		}
	case "rec_start":
		g.startRecording(c)
	case "rec_stop":
		g.finishRecording()
	}
}

// Вызывать под g.mu.
func (g *Game) join(c *Client, m inMsg) {
	if c.player != nil || c.observer {
		return
	}
	id := "observer"
	if m.Observer {
		if !c.local { // наблюдатель допускается только с самого сервера
			return
		}
		c.observer = true
	} else {
		c.player = g.newPlayer(m.Name)
		id = c.player.ID
	}
	g.clients[c] = struct{}{}
	c.push(mustJSON(welcomeMsg{Type: "welcome", ID: id, Layout: g.layout}))
	c.push(g.recStatus())
}

// Вызывать под g.mu.
func (g *Game) newPlayer(name string) *Player {
	name = strings.TrimSpace(name)
	if r := []rune(name); len(r) > maxNameLen {
		name = string(r[:maxNameLen])
	}
	if name == "" {
		g.guestN++
		name = fmt.Sprintf("Гость %d", g.guestN)
	}
	x, y := g.spawnPoint()
	return &Player{
		ID:    strconv.FormatUint(rand.Uint64(), 16),
		Name:  name,
		Color: palette[rand.IntN(len(palette))],
		X:     x, Y: y, Dir: 1,
	}
}

func (c *Client) write(kind int, data []byte) error {
	c.conn.SetWriteDeadline(time.Now().Add(writeWait))
	return c.conn.WriteMessage(kind, data)
}

func (c *Client) writePump() {
	ping := time.NewTicker(pingPeriod)
	defer func() {
		ping.Stop()
		c.conn.Close()
	}()
	for {
		kind, msg := websocket.PingMessage, []byte(nil)
		select {
		case m, ok := <-c.send:
			if !ok {
				c.write(websocket.CloseMessage, nil)
				return
			}
			// JSON всегда начинается с '{', медиапакеты — с байта-тега
			kind, msg = websocket.TextMessage, m
			if m[0] != '{' {
				kind = websocket.BinaryMessage
			}
		case <-ping.C:
		}
		if c.write(kind, msg) != nil {
			return
		}
	}
}
