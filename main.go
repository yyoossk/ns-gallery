// NS Gallery — 初代 Switch の SD カードのアルバム (Nintendo/Album) を
// sys-ftpd などの FTP (ポート 5000) で PC / スマホに表示・
// ダウンロードする単体 GUI。
//
// インストール不要。exe を起動するとローカルサーバーが立ち、
// WebView2 ウィンドウ (無ければ既定ブラウザ) に画面が出る。
// 接続は IP アドレスを入れるだけ (ポートは 5000 固定、匿名ログイン)。
package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"
)

var buildStamp = "dev"

var exeDir string

func main() {
	if exe, err := os.Executable(); err == nil {
		exeDir = filepath.Dir(exe)
	} else {
		exeDir = "."
	}
	cleanupUpdateLeftovers()
	mux := http.NewServeMux()
	mux.HandleFunc("/", pageHandler)
	mux.HandleFunc("/api/update/check", updateCheckHandler)
	mux.HandleFunc("/api/update/apply", updateApplyHandler)
	mux.HandleFunc("/api/check", checkHandler)
	mux.HandleFunc("/api/list", listHandler)
	mux.HandleFunc("/api/file", fileHandler)
	mux.HandleFunc("/api/thumb", thumbHandler)
	mux.HandleFunc("/api/zip", zipHandler)
	mux.HandleFunc("/api/dlstatus", dlStatusHandler)
	mux.HandleFunc("/api/quit", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
		go func() { time.Sleep(300 * time.Millisecond); os.Exit(0) }()
	})

	var ln net.Listener
	var err error
	for _, p := range []int{47670, 47671, 47672, 47673, 47674} {
		ln, err = net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err == nil {
			break
		}
	}
	if ln == nil {
		fmt.Fprintln(os.Stderr, "no free port in 47670-47674")
		os.Exit(1)
	}
	url := fmt.Sprintf("http://%s/?v=%d", ln.Addr().String(), time.Now().UnixNano())
	fmt.Println("NS Gallery:", url)
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	if !openEmbeddedUI(url) {
		openBrowser(url)
		select {}
	}
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	_ = cmd.Start()
}

func pathOf(parts ...string) string {
	return filepath.Join(append([]string{exeDir}, parts...)...)
}
