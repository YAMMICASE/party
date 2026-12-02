package main

import (
	"embed"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
)

//go:embed static
var staticFiles embed.FS

var (
	serverPort = envOr("PORT", "8080")
	mediaDir   = envOr("MEDIA_DIR", "mediastorage") // все сохраняемые файлы (записи и т. д.)
)

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func main() {
	var err error
	if mediaDir, err = filepath.Abs(mediaDir); err != nil {
		log.Fatal(err)
	}
	if err = os.MkdirAll(mediaDir, 0o755); err != nil {
		log.Fatalf("не удалось создать папку %s: %v", mediaDir, err)
	}

	game := NewGame()
	go game.run()

	static, err := fs.Sub(staticFiles, "static")
	if err != nil {
		log.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServerFS(static))
	mux.HandleFunc("/ws", game.handleWS)
	mux.HandleFunc("POST /api/rec/chunk", game.handleRecChunk)
	mux.HandleFunc("POST /api/rec/done", game.handleRecDone)
	mux.HandleFunc("GET /api/rec/list", game.handleRecList)
	mux.HandleFunc("GET /api/rec/download", handleRecDownload)

	log.Printf("Медиа-хранилище: %s", mediaDir)
	log.Printf("Корпоратив запущен: http://localhost:%s", serverPort)
	log.Fatal(http.ListenAndServe(":"+serverPort, mux))
}
