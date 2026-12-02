package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	recMaxDuration  = 5 * time.Minute
	recFlushTimeout = 20 * time.Second // сколько ждём последние куски от наблюдателя
	recMaxChunk     = 16 << 20
	recPrefix       = "party_"
	recExt          = ".webm"
)

type Recording struct {
	ID     string
	Name   string
	By     string
	EndsAt int64 // unix ms

	cmd      *exec.Cmd
	tmpDir   string
	timer    *time.Timer
	done     chan struct{} // закрывается, когда наблюдатель дослал все куски
	doneOnce sync.Once

	fmu  sync.Mutex
	file *os.File // nil после закрытия
}

type recStatusMsg struct {
	Type   string `json:"type"`
	Active bool   `json:"active"`
	By     string `json:"by"`
	ID     string `json:"id"`
	EndsAt int64  `json:"endsAt"`
}

type recItem struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	Time int64  `json:"time"`
}

func isRecName(n string) bool {
	return strings.HasPrefix(n, recPrefix) && strings.HasSuffix(n, recExt) && filepath.Base(n) == n
}

// Вызывать под g.mu.
func (g *Game) recStatus() []byte {
	m := recStatusMsg{Type: "rec_status"}
	if r := g.rec; r != nil {
		m.Active, m.By, m.ID, m.EndsAt = true, r.By, r.ID, r.EndsAt
	}
	return mustJSON(m)
}

func findChrome() string {
	if p := os.Getenv("CHROME_PATH"); p != "" {
		return p
	}
	for _, n := range []string{
		"chromium", "chromium-browser", "google-chrome", "google-chrome-stable",
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
	} {
		if p, err := exec.LookPath(n); err == nil {
			return p
		}
	}
	return ""
}

// launchRecording создаёт файл и запускает headless-браузер-наблюдатель.
func launchRecording(id, by string) (*Recording, error) {
	bin := findChrome()
	if bin == "" {
		return nil, errors.New("на сервере не найден Chromium/Chrome — установите его или задайте CHROME_PATH")
	}
	tmp, err := os.MkdirTemp("", "party-rec-")
	if err != nil {
		return nil, fmt.Errorf("не удалось создать временную папку: %w", err)
	}
	name := recPrefix + id + recExt
	f, err := os.Create(filepath.Join(mediaDir, name))
	if err != nil {
		os.RemoveAll(tmp)
		return nil, fmt.Errorf("не удалось создать файл записи: %w", err)
	}
	cmd := exec.Command(bin,
		"--headless=new", "--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage",
		"--autoplay-policy=no-user-gesture-required",
		"--window-size=1600,1000", "--hide-scrollbars",
		"--user-data-dir="+tmp,
		"http://127.0.0.1:"+serverPort+"/?observer=1&rec="+id)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} // чтобы убить Chromium вместе с дочерними
	if err := cmd.Start(); err != nil {
		f.Close()
		os.Remove(f.Name())
		os.RemoveAll(tmp)
		return nil, fmt.Errorf("не удалось запустить браузер записи: %w", err)
	}
	return &Recording{
		ID: id, Name: name, By: by,
		EndsAt: time.Now().Add(recMaxDuration).UnixMilli(),
		cmd:    cmd, tmpDir: tmp, file: f,
		done: make(chan struct{}),
	}, nil
}

// Вызывать под g.mu; c.player не nil.
func (g *Game) startRecording(c *Client) {
	id := time.Now().Format("20060102_150405")
	if g.rec != nil || g.recs[id] != nil {
		return
	}
	rec, err := launchRecording(id, c.player.Name)
	if err != nil {
		c.push(mustJSON(map[string]string{"type": "rec_error", "text": err.Error()}))
		return
	}
	g.rec, g.recs[id] = rec, rec
	rec.timer = time.AfterFunc(recMaxDuration, func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.rec == rec {
			g.finishRecording()
		}
	})
	g.broadcast(g.recStatus())
	log.Printf("Запись началась: %s (запустил %s)", rec.Name, rec.By)
}

// Вызывать под g.mu. Наблюдатель получит active=false и дошлёт последние куски.
func (g *Game) finishRecording() {
	rec := g.rec
	if rec == nil {
		return
	}
	g.rec = nil
	rec.timer.Stop()
	g.broadcast(g.recStatus())
	go g.finalize(rec)
}

func (g *Game) finalize(rec *Recording) {
	select {
	case <-rec.done:
	case <-time.After(recFlushTimeout):
		log.Printf("Запись %s: наблюдатель не ответил, закрываем по таймауту", rec.Name)
	}
	syscall.Kill(-rec.cmd.Process.Pid, syscall.SIGKILL)
	rec.cmd.Wait()
	os.RemoveAll(rec.tmpDir)

	rec.fmu.Lock()
	var size int64
	if st, err := rec.file.Stat(); err == nil {
		size = st.Size()
	}
	rec.file.Close()
	rec.file = nil
	rec.fmu.Unlock()

	if size == 0 {
		os.Remove(filepath.Join(mediaDir, rec.Name))
	}
	g.mu.Lock()
	delete(g.recs, rec.ID)
	g.mu.Unlock()
	log.Printf("Запись завершена: %s (%d байт)", rec.Name, size)
}

// ---------- HTTP ----------

// observerRec — запись по ?id=, доступ только с самого сервера.
func (g *Game) observerRec(w http.ResponseWriter, r *http.Request) *Recording {
	if !isLoopback(r) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return nil
	}
	g.mu.Lock()
	rec := g.recs[r.URL.Query().Get("id")]
	g.mu.Unlock()
	if rec == nil {
		http.Error(w, "no recording", http.StatusNotFound)
	}
	return rec
}

func (g *Game) handleRecChunk(w http.ResponseWriter, r *http.Request) {
	rec := g.observerRec(w, r)
	if rec == nil {
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, recMaxChunk))
	if err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return
	}
	rec.fmu.Lock()
	if rec.file != nil {
		rec.file.Write(data)
	}
	rec.fmu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (g *Game) handleRecDone(w http.ResponseWriter, r *http.Request) {
	if rec := g.observerRec(w, r); rec != nil {
		rec.doneOnce.Do(func() { close(rec.done) })
		w.WriteHeader(http.StatusNoContent)
	}
}

func (g *Game) handleRecList(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	active := make(map[string]bool, len(g.recs))
	for _, rec := range g.recs {
		active[rec.Name] = true
	}
	g.mu.Unlock()

	entries, err := os.ReadDir(mediaDir)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// ReadDir сортирует по имени, а в имени — время начала: идём с конца, новые сверху
	items := []recItem{}
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if e.IsDir() || !isRecName(e.Name()) || active[e.Name()] {
			continue
		}
		if info, err := e.Info(); err == nil && info.Size() > 0 {
			items = append(items, recItem{Name: e.Name(), Size: info.Size(), Time: info.ModTime().UnixMilli()})
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(items)
}

func handleRecDownload(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	if !isRecName(name) {
		http.Error(w, "bad name", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	http.ServeFile(w, r, filepath.Join(mediaDir, name)) // Content-Type определится по .webm
}
