package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// ---------- テスト用の偽 FTP サーバー (sys-ftpd 相当) ----------
// MLSD / LIST / RETR / SIZE / REST / PASV を実装する。
// 実機の ftpd と同じく SD ルートが FTP ルート。

type fakeFile struct {
	data []byte
}

type fakeFTP struct {
	ln      net.Listener
	mu      sync.Mutex
	dirs    map[string][]fakeEnt // 絶対パス -> 中身
	files   map[string][]byte    // 絶対パス -> 中身
	noMLSD  bool                 // true なら MLSD を 502 で断る (LIST へ落とす確認用)
	noAlbum bool                 // true なら /Nintendo/Album が無い
}

type fakeEnt struct {
	name string
	dir  bool
	size int64
}

func newFakeFTP(t *testing.T) *fakeFTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeFTP{ln: ln, dirs: map[string][]fakeEnt{}, files: map[string][]byte{}}

	jpg := encodeImg(t, "jpeg")
	pngB := encodeImg(t, "png")
	mp4 := []byte("fake-mp4-data-0123456789")

	f.files["/Nintendo/Album/2025/11/14/20251114123456-AAAA.jpg"] = jpg
	f.files["/Nintendo/Album/2025/11/14/20251114120000-BBBB.mp4"] = mp4
	f.files["/Nintendo/Album/2025/10/02/20251002093000-CCCC.png"] = pngB
	f.files["/Nintendo/Album/2025/10/02/readme.txt"] = []byte("not media")

	f.dirs["/Nintendo/Album"] = []fakeEnt{{"2025", true, 0}}
	f.dirs["/Nintendo/Album/2025"] = []fakeEnt{{"11", true, 0}, {"10", true, 0}}
	f.dirs["/Nintendo/Album/2025/11"] = []fakeEnt{{"14", true, 0}}
	f.dirs["/Nintendo/Album/2025/10"] = []fakeEnt{{"02", true, 0}}
	f.dirs["/Nintendo/Album/2025/11/14"] = []fakeEnt{
		{"20251114123456-AAAA.jpg", false, int64(len(jpg))},
		{"20251114120000-BBBB.mp4", false, int64(len(mp4))},
	}
	f.dirs["/Nintendo/Album/2025/10/02"] = []fakeEnt{
		{"20251002093000-CCCC.png", false, int64(len(pngB))},
		{"readme.txt", false, 9},
	}
	go f.serve()
	t.Cleanup(func() { ln.Close() })
	return f
}

func encodeImg(t *testing.T, kind string) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 64, 32))
	var buf bytes.Buffer
	var err error
	if kind == "png" {
		err = png.Encode(&buf, img)
	} else {
		err = jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85})
	}
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func (f *fakeFTP) port() int { return f.ln.Addr().(*net.TCPAddr).Port }

func (f *fakeFTP) serve() {
	for {
		c, err := f.ln.Accept()
		if err != nil {
			return
		}
		go f.handle(c)
	}
}

func (f *fakeFTP) handle(c net.Conn) {
	defer c.Close()
	br := bufio.NewReader(c)
	reply := func(code int, msg string) { fmt.Fprintf(c, "%d %s\r\n", code, msg) }
	reply(220, "fake ftpd ready")
	var dataLn net.Listener
	var restOff int64
	openData := func() (net.Conn, error) {
		if dataLn == nil {
			return nil, fmt.Errorf("no pasv")
		}
		conn, err := dataLn.Accept()
		dataLn.Close()
		dataLn = nil
		return conn, err
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return
		}
		parts := strings.SplitN(strings.TrimRight(line, "\r\n"), " ", 2)
		cmd := strings.ToUpper(parts[0])
		arg := ""
		if len(parts) > 1 {
			arg = parts[1]
		}
		switch cmd {
		case "USER":
			reply(230, "ok")
		case "PASS":
			reply(230, "ok")
		case "TYPE":
			reply(200, "ok")
		case "NOOP":
			reply(200, "ok")
		case "QUIT":
			reply(221, "bye")
			return
		case "CWD":
			if arg == galAlbumRoot && !f.noAlbum {
				reply(250, "ok")
			} else if arg == "/" {
				reply(250, "ok")
			} else {
				reply(550, "no such dir")
			}
		case "PASV":
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				reply(425, "cannot")
				continue
			}
			dataLn = l
			p := l.Addr().(*net.TCPAddr).Port
			reply(227, fmt.Sprintf("Entering Passive Mode (127,0,0,1,%d,%d)", p/256, p%256))
		case "MLSD", "LIST":
			if cmd == "MLSD" && f.noMLSD {
				reply(502, "not implemented")
				continue
			}
			ents, ok := f.dirs[arg]
			if !ok {
				reply(550, "no such dir")
				continue
			}
			dc, err := openData()
			if err != nil {
				reply(425, "no data")
				continue
			}
			reply(150, "opening")
			var sb strings.Builder
			for _, e := range ents {
				if cmd == "MLSD" {
					if e.dir {
						fmt.Fprintf(&sb, "type=dir;modify=20251101000000; %s\r\n", e.name)
					} else {
						fmt.Fprintf(&sb, "type=file;size=%d;modify=20251101000000; %s\r\n", e.size, e.name)
					}
				} else {
					if e.dir {
						fmt.Fprintf(&sb, "drwxr-xr-x 1 user group 0 Nov 01  2025 %s\r\n", e.name)
					} else {
						fmt.Fprintf(&sb, "-rw-r--r-- 1 user group %d Nov 01  2025 %s\r\n", e.size, e.name)
					}
				}
			}
			io.WriteString(dc, sb.String())
			dc.Close()
			reply(226, "done")
		case "SIZE":
			if data, ok := f.files[arg]; ok {
				reply(213, strconv.Itoa(len(data)))
			} else {
				reply(550, "no such file")
			}
		case "REST":
			restOff, _ = strconv.ParseInt(arg, 10, 64)
			reply(350, "ok")
		case "RETR":
			data, ok := f.files[arg]
			if !ok {
				reply(550, "no such file")
				continue
			}
			dc, err := openData()
			if err != nil {
				reply(425, "no data")
				continue
			}
			reply(150, "opening")
			if restOff > 0 && restOff < int64(len(data)) {
				data = data[restOff:]
			}
			restOff = 0
			dc.Write(data)
			dc.Close()
			reply(226, "done")
		default:
			reply(502, "not implemented")
		}
	}
}

// useFake は偽サーバーへ向くよう galPort を差し替える。
func useFake(t *testing.T, f *fakeFTP) {
	t.Helper()
	old := galPort
	galPort = f.port()
	// プールに残ったセッションは捨てる
	galPoolMu.Lock()
	galPoolSlots = map[string]*galPoolSlot{}
	galPoolMu.Unlock()
	t.Cleanup(func() { galPort = old })
}

// ---------- テスト ----------

func TestListWalk(t *testing.T) {
	f := newFakeFTP(t)
	useFake(t, f)
	req := httptest.NewRequest("GET", "/api/list?ip=127.0.0.1", nil)
	rec := httptest.NewRecorder()
	listHandler(rec, req)
	if rec.Code != 200 {
		t.Fatalf("list status %d: %s", rec.Code, rec.Body.String())
	}
	var j struct {
		Items  []galItem `json:"items"`
		Photos int       `json:"photos"`
		Videos int       `json:"videos"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &j); err != nil {
		t.Fatal(err)
	}
	if len(j.Items) != 3 || j.Photos != 2 || j.Videos != 1 {
		t.Fatalf("items=%d photos=%d videos=%d", len(j.Items), j.Photos, j.Videos)
	}
	// 新しい順
	if j.Items[0].Name != "20251114123456-AAAA.jpg" || j.Items[1].Type != "video" || j.Items[2].Name != "20251002093000-CCCC.png" {
		t.Fatalf("order wrong: %+v", j.Items)
	}
	if j.Items[0].Taken != "20251114123456" {
		t.Fatalf("taken: %q", j.Items[0].Taken)
	}
}

func TestListFallbackLIST(t *testing.T) {
	f := newFakeFTP(t)
	f.noMLSD = true
	useFake(t, f)
	items, err := galWalk("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 {
		t.Fatalf("items=%d", len(items))
	}
}

func TestCheckNoAlbum(t *testing.T) {
	f := newFakeFTP(t)
	f.noAlbum = true
	useFake(t, f)
	req := httptest.NewRequest("GET", "/api/check?ip=127.0.0.1", nil)
	rec := httptest.NewRecorder()
	checkHandler(rec, req)
	var j map[string]string
	json.Unmarshal(rec.Body.Bytes(), &j)
	if j["error"] != errCodeNoFolder {
		t.Fatalf("want nofolder, got %v (status %d)", j, rec.Code)
	}
}

func TestCheckBadIP(t *testing.T) {
	req := httptest.NewRequest("GET", "/api/check?ip=not-an-ip", nil)
	rec := httptest.NewRecorder()
	checkHandler(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status %d", rec.Code)
	}
}

func TestThumbAndFileRange(t *testing.T) {
	f := newFakeFTP(t)
	useFake(t, f)

	// サムネイル
	req := httptest.NewRequest("GET", "/api/thumb?ip=127.0.0.1&path=2025/11/14/20251114123456-AAAA.jpg", nil)
	rec := httptest.NewRecorder()
	thumbHandler(rec, req)
	if rec.Code != 200 || rec.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("thumb: %d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	if rec.Body.Len() == 0 {
		t.Fatal("thumb empty")
	}

	// 動画はサムネイル対象外
	req = httptest.NewRequest("GET", "/api/thumb?ip=127.0.0.1&path=2025/11/14/20251114120000-BBBB.mp4", nil)
	rec = httptest.NewRecorder()
	thumbHandler(rec, req)
	if rec.Code != 404 {
		t.Fatalf("video thumb status %d", rec.Code)
	}

	// Range 取得 (動画シーク)
	mp4len := int64(len(f.files["/Nintendo/Album/2025/11/14/20251114120000-BBBB.mp4"]))
	req = httptest.NewRequest("GET", "/api/file?ip=127.0.0.1&path=2025/11/14/20251114120000-BBBB.mp4", nil)
	req.Header.Set("Range", "bytes=5-9")
	rec = httptest.NewRecorder()
	fileHandler(rec, req)
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("range status %d", rec.Code)
	}
	want := fmt.Sprintf("bytes 5-9/%d", mp4len)
	if rec.Header().Get("Content-Range") != want {
		t.Fatalf("content-range %q want %q", rec.Header().Get("Content-Range"), want)
	}
	if rec.Body.String() != "mp4-d" { // offset 5..9 of "fake-mp4-data-..."
		t.Fatalf("range body %q", rec.Body.String())
	}
}

func TestZip(t *testing.T) {
	f := newFakeFTP(t)
	useFake(t, f)
	url := "/api/zip?ip=127.0.0.1&p=2025/11/14/20251114123456-AAAA.jpg&p=2025/10/02/20251002093000-CCCC.png"
	req := httptest.NewRequest("GET", url, nil)
	rec := httptest.NewRecorder()
	zipHandler(rec, req)
	if rec.Code != 200 {
		t.Fatalf("zip status %d: %s", rec.Code, rec.Body.String())
	}
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	if len(zr.File) != 2 {
		t.Fatalf("zip entries %d", len(zr.File))
	}
	names := map[string]bool{}
	for _, zf := range zr.File {
		names[zf.Name] = true
	}
	if !names["2025/11/14/20251114123456-AAAA.jpg"] || !names["2025/10/02/20251002093000-CCCC.png"] {
		t.Fatalf("zip names %v", names)
	}
}

func TestZipNoSel(t *testing.T) {
	req := httptest.NewRequest("GET", "/api/zip?ip=127.0.0.1", nil)
	rec := httptest.NewRecorder()
	zipHandler(rec, req)
	var j map[string]string
	json.Unmarshal(rec.Body.Bytes(), &j)
	if j["error"] != errCodeNoSel {
		t.Fatalf("want nosel, got %v", j)
	}
}

func TestUnits(t *testing.T) {
	if got := takenFromName("20251114123456-AAAA.jpg"); got != "20251114123456" {
		t.Fatalf("taken %q", got)
	}
	if got := takenFromName("photo.jpg"); got != "" {
		t.Fatalf("taken %q", got)
	}
	if got := takenFromName("20251301123456-x.jpg"); got != "" { // 13月は無効
		t.Fatalf("taken %q", got)
	}
	if _, _, ok := parseRange("bytes=10-19", 100); !ok {
		t.Fatal("range 10-19")
	}
	if a, b, ok := parseRange("bytes=-10", 100); !ok || a != 90 || b != 99 {
		t.Fatalf("suffix range %d %d %v", a, b, ok)
	}
	if _, _, ok := parseRange("bytes=200-300", 100); ok {
		t.Fatal("range beyond total")
	}
	if _, ok := galCleanRel("../etc/passwd.jpg"); ok {
		t.Fatal("traversal accepted")
	}
	if rel, ok := galCleanRel("2025/11/14/a.jpg"); !ok || rel != "2025/11/14/a.jpg" {
		t.Fatalf("clean %q %v", rel, ok)
	}
	if galMediaType("a.MP4") != "video" || galMediaType("a.txt") != "" {
		t.Fatal("media type")
	}
}
