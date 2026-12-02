package main

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const recMax = 5 * time.Minute

type Recording struct {
	ID     string
	Name   string
	By     string
	EndsAt int64
	file   *os.File
	cmd    *exec.Cmd
	tmpDir string
	timer  *time.Timer
	fmu    sync.Mutex
	closed bool
	done   chan struct{} // закрывается, когда наблюдатель досла�л все куски
}

type recStatusMsg struct {
	Type   string `json:"type"`
	Active bool   `json:"active"`
	By     string `json:"by"`
	ID     string `json:"id"`
	EndsAt int64  `json:"endsAt"`
}

// вызывать под g.mu
func (g *Game) recStatus() []byte {
	m := recStatusMsg{Type: "rec_status"}
	if g.rec != nil {
		m.Active = true
		m.By = g.rec.By
		m.ID = g.rec.ID
		m.EndsAt = g.rec.EndsAt
	}
	b, _ := json.Marshal(m)
	return b
}

// вызывать под g.mu
func (g *Game) humans() int {
	n := 0
	for c := range g.clients {
		if c.player != nil {
			n++
		}
	}
	return n
}

func findChrome() string {
	if p := os.Getenv("CHROME_PATH"); p != "" {
		return p
	}
	for _, n := range []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable", "chrome"} {
		if p, err := exec.LookPath(n); err == nil {
			return p
		}
	}
	for _, p := range []string{
		`C:\Program Files\Google\Chrome\Application\chrome.exe`,
		`C:\Program Files (x86)\Google\Chrome\Application\chrome.exe`,
		`/Applications/Google Chrome.app/Contents/MacOS/Google Chrome`,
	} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

func (c *Client) sendError(text string) {
	b, _ := json.Marshal(map[string]string{"type": "rec_error", "text": text})
	select {
	case c.send <- b:
	default:
	}
}

// вызывать под g.mu
func (g *Game) startRecording(c *Client) {
	if g.rec != nil || c.player == nil {
		return
	}
	bin := findChrome()
	if bin == "" {
		c.sendError("На сервере не найден Chromium/Chrome. Установите его или задайте CHROME_PATH.")
		return
	}
	if err := os.MkdirAll(MediaDir, 0o755); err != nil {
		c.sendError("Не удалось создать папку mediastorage: " + err.Error())
		return
	}
	id := time.Now().Format("20060102_150405")
	name := "party_" + id + ".webm"
	f, err := os.Create(filepath.Join(MediaDir, name))
	if err != nil {
		c.sendError("Не удалось создать файл записи: " + err.Error())
		return
	}
	tmp, _ := os.MkdirTemp("", "party-rec-")
	url := "http://127.0.0.1:" + serverPort + "/?observer=1&rec=" + id
	cmd := exec.Command(bin,
		"--headless=new", "--no-sandbox", "--disable-gpu",
		"--autoplay-policy=no-user-gesture-required",
		"--window-size=1600,1000", "--hide-scrollbars",
		"--user-data-dir="+tmp, url)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		f.Close()
		os.Remove(f.Name())
		os.RemoveAll(tmp)
		c.sendError("Не удалось запустить браузер записи: " + err.Error())
		return
	}

	rec := &Recording{
		ID: id, Name: name, By: c.player.Name,
		EndsAt: time.Now().Add(recMax).UnixMilli(),
		file:   f, cmd: cmd, tmpDir: tmp,
		done: make(chan struct{}),
	}
	g.rec = rec
	g.recs[id] = rec
	rec.timer = time.AfterFunc(recMax, func() {
		g.mu.Lock()
		if g.rec == rec {
			g.finishRecording()
		}
		g.mu.Unlock()
	})
	g.broadcast(g.recStatus())
	log.Printf("Запись началась: %s (запустил %s)", name, c.player.Name)
}

// вызывать под g.mu
func (g *Game) finishRecording() {
	rec := g.rec
	if rec == nil {
		return
	}
	g.rec = nil
	rec.timer.Stop()
	g.broadcast(g.recStatus()) // наблюдатель получит active=false и дослёт последние куски

	go func() {
		select {
		case <-rec.done: // наблюдатель сообщил, что всё отправил
		case <-time.After(20 * time.Second):
			log.Printf("Запись %s: наблюдатель не ответил, закрываем по таймауту", rec.Name)
		}
		if rec.cmd.Process != nil {
			syscall.Kill(-rec.cmd.Process.Pid, syscall.SIGKILL)
		}
		rec.cmd.Wait()

		rec.fmu.Lock()
		rec.closed = true
		size := int64(0)
		if st, err := rec.file.Stat(); err == nil {
			size = st.Size()
		}
		rec.file.Close()
		rec.fmu.Unlock()

		if size == 0 {
			log.Printf("Запись %s пустая, удаляем", rec.Name)
			os.Remove(filepath.Join(MediaDir, rec.Name))
		}
		os.RemoveAll(rec.tmpDir)
		g.mu.Lock()
		delete(g.recs, rec.ID)
		g.mu.Unlock()
		log.Printf("Запись завершена: %s (%d байт)", rec.Name, size)
	}()
}

// ---------- HTTP ----------

func (g *Game) handleRecChunk(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || !isLoopback(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	g.mu.Lock()
	rec := g.recs[r.URL.Query().Get("id")]
	g.mu.Unlock()
	if rec == nil {
		http.Error(w, "no recording", http.StatusNotFound)
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<20))
	if err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	rec.fmu.Lock()
	if !rec.closed {
		rec.file.Write(data)
	}
	rec.fmu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// Наблюдатель сообщает, что все куски отправлены
func (g *Game) handleRecDone(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || !isLoopback(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	g.mu.Lock()
	rec := g.recs[r.URL.Query().Get("id")]
	g.mu.Unlock()
	if rec != nil {
		select {
		case <-rec.done:
		default:
			close(rec.done)
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

type recItem struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	Time int64  `json:"time"`
}

func (g *Game) handleRecList(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	active := map[string]bool{}
	for _, rec := range g.recs {
		active[rec.Name] = true
	}
	g.mu.Unlock()

	items := []recItem{}
	entries, _ := os.ReadDir(MediaDir)
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasPrefix(n, "party_") || !strings.HasSuffix(n, ".webm") || active[n] {
			continue
		}
		info, err := e.Info()
		if err != nil || info.Size() == 0 {
			continue
		}
		items = append(items, recItem{Name: n, Size: info.Size(), Time: info.ModTime().UnixMilli()})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Time > items[j].Time })
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(items)
}

func (g *Game) handleRecDownload(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	if name == "" || filepath.Base(name) != name || !strings.HasPrefix(name, "party_") || !strings.HasSuffix(name, ".webm") {
		http.Error(w, "bad name", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "video/webm")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	http.ServeFile(w, r, filepath.Join(MediaDir, name))
}
