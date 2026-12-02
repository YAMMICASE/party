package main

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

// humansLeft — вызывать под g.mu
func (g *Game) checkRecordingStop(c *Client) {
	if g.rec != nil && (c.observer || g.humans() == 0) {
		g.finishRecording()
	}
}

func (g *Game) readPump(c *Client) {
	defer func() {
		g.mu.Lock()
		if g.clients[c] {
			delete(g.clients, c)
		}
		// Если вещающий вышел — освобождаем сцену
		if c.player != nil && g.streamerID == c.player.ID {
			g.streamerID = ""
			g.streamerName = ""
			statusMsg, _ := json.Marshal(ScreenStatusMsg{
				Type:   "screen_status",
				Active: false,
			})
			g.broadcast(statusMsg)
		}
		// Все вышли (или упал наблюдатель) — останавливаем запись
		g.checkRecordingStop(c)
		close(c.send)
		g.mu.Unlock()
		c.conn.Close()
	}()

	c.conn.SetReadLimit(2 * 1024 * 1024) // 2 МБ лимит под кадры вебкамеры
	c.conn.SetReadDeadline(time.Now().Add(60 * time.Second))
	c.conn.SetPongHandler(func(string) error {
		c.conn.SetReadDeadline(time.Now().Add(60 * time.Second))
		return nil
	})

	for {
		msgType, data, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		c.conn.SetReadDeadline(time.Now().Add(60 * time.Second))

		// 1) БИНАРНЫЕ СООБЩЕНИЯ (Аудио и Видео)
		if msgType == websocket.BinaryMessage {
			if c.player == nil || len(data) < 2 {
				continue
			}
			tag := data[0] // 0x01 = Аудио, 0x02 = Видео

			// Видео транслирует ТОЛЬКО действующий ведущий
			if tag == 0x02 {
				g.mu.Lock()
				isCurrentStreamer := (g.streamerID == c.player.ID)
				g.mu.Unlock()
				if !isCurrentStreamer {
					continue
				}
			}

			idBytes := []byte(c.player.ID)
			// Пакет: [Tag 1b] + [ID_Len 1b] + [ID] + [Payload]
			packet := make([]byte, 2+len(idBytes)+len(data)-1)
			packet[0] = tag
			packet[1] = byte(len(idBytes))
			copy(packet[2:], idBytes)
			copy(packet[2+len(idBytes):], data[1:])

			g.mu.Lock()
			for other := range g.clients {
				if other != c && (other.player != nil || other.observer) {
					select {
					case other.send <- packet:
					default:
					}
				}
			}
			g.mu.Unlock()
			continue
		}

		// 2) ТЕКСТОВЫЕ JSON-СООБЩЕНИЯ
		var m InMsg
		if json.Unmarshal(data, &m) != nil {
			continue
		}

		g.mu.Lock()
		switch m.Type {
		case "join":
			if c.player != nil || c.observer {
				break
			}

			// Служебный наблюдатель для записи: только с локального адреса
			if m.Observer {
				if !c.local {
					break
				}
				c.observer = true
				g.clients[c] = true
				cur := g.layout
				cur.Screen.On = g.streamerID != ""
				cur.Screen.StreamerID = g.streamerID
				cur.Screen.StreamerName = g.streamerName
				w, _ := json.Marshal(WelcomeMsg{Type: "welcome", ID: "observer", Layout: cur})
				c.send <- w
				c.send <- g.recStatus()
				break
			}

			name := strings.TrimSpace(m.Name)
			if rs := []rune(name); len(rs) > 16 {
				name = string(rs[:16])
			}
			if name == "" {
				g.guestN++
				name = fmt.Sprintf("Гость %d", g.guestN)
			}
			x, y := g.spawnPoint()
			c.player = &Player{
				ID:    fmt.Sprintf("%x", rand.Int63()),
				Name:  name,
				Color: palette[rand.Intn(len(palette))],
				X:     x, Y: y, Dir: 1,
			}
			g.clients[c] = true

			currLayout := g.layout
			currLayout.Screen.On = (g.streamerID != "")
			currLayout.Screen.StreamerID = g.streamerID
			currLayout.Screen.StreamerName = g.streamerName

			w, _ := json.Marshal(WelcomeMsg{Type: "welcome", ID: c.player.ID, Layout: currLayout})
			c.send <- w
			c.send <- g.recStatus()

		case "input":
			if c.player != nil {
				c.player.input = m.Input
			}

		case "action":
			if c.player != nil {
				if d, ok := actionDur[m.Action]; ok {
					if c.player.Action == m.Action {
						c.player.Action = ""
					} else {
						c.player.Action = m.Action
						c.player.ActionEnd = time.Now().Add(d).UnixMilli()
					}
				}
			}

		case "start_screen":
			if c.player != nil {
				// Эксклюзивный захват экрана
				if g.streamerID == "" || g.streamerID == c.player.ID {
					g.streamerID = c.player.ID
					g.streamerName = c.player.Name
					status, _ := json.Marshal(ScreenStatusMsg{
						Type:         "screen_status",
						Active:       true,
						StreamerID:   g.streamerID,
						StreamerName: g.streamerName,
					})
					g.broadcast(status)
				}
			}

		case "stop_screen":
			if c.player != nil && g.streamerID == c.player.ID {
				g.streamerID = ""
				g.streamerName = ""
				status, _ := json.Marshal(ScreenStatusMsg{
					Type:   "screen_status",
					Active: false,
				})
				g.broadcast(status)
			}

		case "rec_start":
			g.startRecording(c)

		case "rec_stop":
			if c.player != nil {
				g.finishRecording()
			}
		}
		g.mu.Unlock()
	}
}

func (c *Client) writePump() {
	ping := time.NewTicker(30 * time.Second)
	defer func() {
		ping.Stop()
		c.conn.Close()
	}()
	for {
		select {
		case msg, ok := <-c.send:
			c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if !ok {
				c.conn.WriteMessage(websocket.CloseMessage, nil)
				return
			}
			mType := websocket.TextMessage
			if len(msg) > 0 && msg[0] != '{' {
				mType = websocket.BinaryMessage
			}
			if err := c.conn.WriteMessage(mType, msg); err != nil {
				return
			}
		case <-ping.C:
			c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}
