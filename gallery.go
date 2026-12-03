package main

// Gallery: 初代 Switch の SD カードのアルバム (Nintendo/Album) を
// FTP で表示する。FTP サーバーは sys-ftpd / sys-ftpd-ovl / ftpd.nro
// のいずれでもよく、ポートは 5000 固定・匿名ログイン
// (ユーザーのブログ記事の運用に合わせた)。
//
// 画面はサムネイルの一覧で、タップすると拡大表示 (動画は再生) と
// 詳細とダウンロードができる。複数選択の一括 ZIP ダウンロード、
// 写真/動画・年月の絞り込み、一覧表示への切替も持つ
// (kaiHEN Installer のギャラリーと同じ操作系)。
//
// 本体保存メモリーのアルバムは FTP では取り出せない (暗号化されて
// いて本体のアルバム機能でしか読めない) ため、対象は SD カードだけ。
//
// 削除は持たない: アルバムのファイルを FTP で消すと、本体の
// アルバムに消せないゴースト項目が残るため (kaiHEN Installer と同じ判断)。

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	_ "image/png"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	galAlbumRoot = "/Nintendo/Album"
	galThumbMax  = 480
	galFileMax   = 64 << 20 // sanity cap for thumbnail source reads
)

// galPort は FTP のポート (5000 固定)。テストで差し替えられるよう var。
var galPort = 5000

// ---------- 小物 ----------

func validIP(s string) bool { return net.ParseIP(strings.TrimSpace(s)) != nil }

// エラーはコードで返し、画面側が表示言語に訳す。
const (
	errCodeConnect  = "connect"
	errCodeNoFolder = "nofolder"
	errCodeBadIP    = "badip"
	errCodeList     = "list"
	errCodeBadFile  = "badfile"
	errCodeNoSel    = "nosel"
)

func writeErr(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// lanDial は LAN 向けのダイヤル。Android シェルが NS_LAN_IP
// (Wi-Fi のアドレス) を渡した場合はそこに束縛する: インターネットの
// 無い Wi-Fi ではモバイルデータが既定経路になり、束縛しないと
// LAN に届かない (kaiHEN Installer / Vita Gallery と同じ対策)。
// 失敗時は束縛なしで再試行する。
func lanDial(addr string, timeout time.Duration) (net.Conn, error) {
	if ip := net.ParseIP(strings.TrimSpace(os.Getenv("NS_LAN_IP"))); ip != nil && ip.To4() != nil {
		d := &net.Dialer{LocalAddr: &net.TCPAddr{IP: ip}, Timeout: timeout}
		if conn, err := d.Dial("tcp", addr); err == nil {
			return conn, nil
		}
	}
	return net.DialTimeout("tcp", addr, timeout)
}

// ---------- FTP 読み取り ----------

type ftpReader struct {
	conn net.Conn
	buf  []byte
}

func newFTPReader(c net.Conn) *ftpReader { return &ftpReader{conn: c} }

func (f *ftpReader) readLine() (string, error) {
	for {
		if i := bytes.IndexByte(f.buf, '\n'); i >= 0 {
			line := string(f.buf[:i+1])
			f.buf = f.buf[i+1:]
			return strings.TrimRight(line, "\r\n"), nil
		}
		tmp := make([]byte, 4096)
		n, err := f.conn.Read(tmp)
		if n > 0 {
			f.buf = append(f.buf, tmp[:n]...)
		}
		if err != nil {
			return "", err
		}
	}
}

func (f *ftpReader) readReply() (int, string) {
	line, err := f.readLine()
	if err != nil {
		return 0, ""
	}
	code := 0
	fmt.Sscanf(line, "%d", &code)
	if len(line) > 3 && line[3] == '-' {
		for {
			l2, err := f.readLine()
			if err != nil {
				break
			}
			if len(l2) > 3 {
				c2 := 0
				fmt.Sscanf(l2, "%d", &c2)
				if c2 == code && l2[3] == ' ' {
					line = l2
					break
				}
			}
		}
	}
	return code, line
}

// ---------- FTP セッション ----------

var (
	errGalConnect = errors.New("connect")
	errGalNoAlbum = errors.New("no album folder")
)

type galSession struct {
	ctrl net.Conn
	rd   *ftpReader
	// broken は制御接続の状態が信用できなくなったときに立つ
	// (転送の失敗や切断)。応答コードの失敗 (MLSD 拒否や
	// ファイル無し) では立てない: セッションは同期したままで再利用できる。
	broken bool
}

func galConnect(ip string) (*galSession, error) {
	ctrl, err := lanDial(net.JoinHostPort(ip, strconv.Itoa(galPort)), 8*time.Second)
	if err != nil {
		return nil, errGalConnect
	}
	s := &galSession{ctrl: ctrl}
	ctrl.SetDeadline(time.Now().Add(300 * time.Second))
	s.rd = newFTPReader(ctrl)
	if code, _ := s.rd.readReply(); code != 220 {
		ctrl.Close()
		return nil, errGalConnect
	}
	code, _ := s.cmd("USER anonymous")
	if code == 331 {
		code, _ = s.cmd("PASS guest@")
	}
	if code != 230 && code != 202 {
		ctrl.Close()
		return nil, errGalConnect
	}
	s.cmd("TYPE I")
	// アルバムフォルダの有無を CWD で確認する (SD ルートが前提)。
	if code, _ := s.cmd("CWD " + galAlbumRoot); code != 250 {
		ctrl.Close()
		return nil, errGalNoAlbum
	}
	return s, nil
}

func (s *galSession) cmd(c string) (int, string) {
	fmt.Fprintf(s.ctrl, "%s\r\n", c)
	code, line := s.rd.readReply()
	if code == 0 { // readReply は転送失敗を 0 で知らせる
		s.broken = true
	}
	return code, line
}

func (s *galSession) close() {
	s.cmd("QUIT")
	s.ctrl.Close()
}

// pasv はパッシブのデータ接続を開く。
func (s *galSession) pasv() (net.Conn, error) {
	code, line := s.cmd("PASV")
	if code != 227 {
		return nil, fmt.Errorf("PASV: %d", code)
	}
	i := strings.Index(line, "(")
	j := strings.Index(line, ")")
	if i < 0 || j <= i {
		return nil, errors.New("PASV: bad reply")
	}
	parts := strings.Split(line[i+1:j], ",")
	if len(parts) != 6 {
		return nil, errors.New("PASV: bad reply")
	}
	n := make([]int, 6)
	for k, p := range parts {
		v, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil {
			return nil, errors.New("PASV: bad reply")
		}
		n[k] = v
	}
	host := fmt.Sprintf("%d.%d.%d.%d", n[0], n[1], n[2], n[3])
	dc, err := lanDial(net.JoinHostPort(host, strconv.Itoa(n[4]*256+n[5])), 10*time.Second)
	if err != nil {
		s.broken = true
	}
	return dc, err
}

// transfer はデータコマンドを実行してデータ接続を返す。呼び出し側が
// EOF まで読んで finish で最終応答を読む。
func (s *galSession) transfer(cmd string) (net.Conn, error) {
	dc, err := s.pasv()
	if err != nil {
		return nil, err
	}
	code, _ := s.cmd(cmd)
	if code != 150 && code != 125 {
		dc.Close()
		return nil, fmt.Errorf("%s: %d", cmd, code)
	}
	return dc, nil
}

func (s *galSession) finish() {
	if code, _ := s.rd.readReply(); code == 0 { // 通常は 226/250
		s.broken = true
	}
}

type galEntry struct {
	Name string
	Dir  bool
	Size int64
}

// list は絶対 FTP パスのフォルダの中身を返す。
func (s *galSession) list(abs string) ([]galEntry, error) {
	if ents, err := s.listCmd("MLSD " + abs); err == nil {
		return ents, nil
	}
	return s.listCmd("LIST " + abs)
}

func (s *galSession) listCmd(cmd string) ([]galEntry, error) {
	dc, err := s.transfer(cmd)
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(dc, 8<<20))
	dc.Close()
	s.finish()
	if err != nil {
		s.broken = true
		return nil, err
	}
	var out []galEntry
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		if strings.HasPrefix(cmd, "MLSD") {
			if e, ok := parseMLSDLine(line); ok {
				out = append(out, e)
			}
		} else {
			if e, ok := parseLISTLineAny(line); ok {
				out = append(out, e)
			}
		}
	}
	return out, nil
}

// parseMLSDLine は "type=dir;modify=...; name" 形式を解釈する。
func parseMLSDLine(line string) (galEntry, bool) {
	i := strings.Index(line, " ")
	if i < 0 {
		return galEntry{}, false
	}
	facts, name := line[:i], strings.TrimSpace(line[i+1:])
	if name == "." || name == ".." || name == "" {
		return galEntry{}, false
	}
	e := galEntry{Name: name}
	for _, f := range strings.Split(facts, ";") {
		kv := strings.SplitN(f, "=", 2)
		if len(kv) != 2 {
			continue
		}
		switch strings.ToLower(kv[0]) {
		case "type":
			e.Dir = strings.EqualFold(kv[1], "dir")
		case "size":
			e.Size, _ = strconv.ParseInt(kv[1], 10, 64)
		}
	}
	return e, true
}

// parseLISTLineAny は unix 形式と DOS 形式の両方の LIST を解釈する。
func parseLISTLineAny(line string) (galEntry, bool) {
	if e, ok := parseUnixLISTLine(line); ok {
		return e, true
	}
	return parseDOSLISTLine(line)
}

func parseUnixLISTLine(line string) (galEntry, bool) {
	if len(line) < 2 || (line[0] != '-' && line[0] != 'd' && line[0] != 'l') {
		return galEntry{}, false
	}
	f := strings.Fields(line)
	if len(f) < 9 {
		return galEntry{}, false
	}
	size, err := strconv.ParseInt(f[4], 10, 64)
	if err != nil {
		return galEntry{}, false
	}
	name := strings.Join(f[8:], " ")
	if name == "." || name == ".." {
		return galEntry{}, false
	}
	return galEntry{Name: name, Dir: line[0] == 'd', Size: size}, true
}

// DOS 形式: "01-15-26  01:23PM       <DIR>          folder" /
//
//	"01-15-26  01:23PM              12345 file.jpg"
func parseDOSLISTLine(line string) (galEntry, bool) {
	f := strings.Fields(line)
	if len(f) < 4 {
		return galEntry{}, false
	}
	if strings.EqualFold(f[2], "<DIR>") {
		name := strings.Join(f[3:], " ")
		if name == "." || name == ".." {
			return galEntry{}, false
		}
		return galEntry{Name: name, Dir: true}, true
	}
	size, err := strconv.ParseInt(f[2], 10, 64)
	if err != nil {
		return galEntry{}, false
	}
	name := strings.Join(f[3:], " ")
	if name == "." || name == ".." {
		return galEntry{}, false
	}
	return galEntry{Name: name, Size: size}, true
}

// retr はファイル (絶対 FTP パス) を offset から流す。
func (s *galSession) retr(abs string, offset int64, w io.Writer) error {
	dc, err := s.pasv()
	if err != nil {
		return err
	}
	if offset > 0 {
		if code, _ := s.cmd("REST " + strconv.FormatInt(offset, 10)); code != 350 {
			dc.Close()
			return fmt.Errorf("REST: %d", code)
		}
	}
	code, _ := s.cmd("RETR " + abs)
	if code != 150 && code != 125 {
		dc.Close()
		return fmt.Errorf("RETR: %d", code)
	}
	_, err = io.Copy(w, dc)
	dc.Close()
	s.finish()
	if err != nil {
		// データが途中で切れた。制御側が同期しているか不明なので再利用しない。
		s.broken = true
	}
	return err
}

func (s *galSession) size(abs string) (int64, bool) {
	code, line := s.cmd("SIZE " + abs)
	if code != 213 {
		return 0, false
	}
	f := strings.Fields(line)
	if len(f) < 2 {
		return 0, false
	}
	n, err := strconv.ParseInt(f[len(f)-1], 10, 64)
	return n, err == nil
}

// ---------- アルバムのモデル ----------

type galItem struct {
	Path  string `json:"path"`  // アルバムルートからの相対パス
	Name  string `json:"name"`  // ファイル名
	Type  string `json:"type"`  // photo | video
	Size  int64  `json:"size"`  // バイト数 (サーバーが言わない場合は 0)
	Taken string `json:"taken"` // ファイル名先頭の "20251114123456"、無ければ ""
}

func galMediaType(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".jpg", ".jpeg", ".png":
		return "photo"
	case ".mp4":
		return "video"
	}
	return ""
}

// takenFromName は Switch のアルバムのファイル名が先頭に持つ
// 撮影日時 (yyyyMMddHHmmss) を取り出す。無ければ ""。
func takenFromName(name string) string {
	if len(name) < 14 {
		return ""
	}
	t := name[:14]
	for _, c := range t {
		if c < '0' || c > '9' {
			return ""
		}
	}
	mo, _ := strconv.Atoi(t[4:6])
	dy, _ := strconv.Atoi(t[6:8])
	hh, _ := strconv.Atoi(t[8:10])
	if mo < 1 || mo > 12 || dy < 1 || dy > 31 || hh > 23 {
		return ""
	}
	return t
}

// galWalk はアルバムルート以下の全メディアファイルを集める
// (並びは YYYY/MM/DD だが、深さ4までならどんな入れ子でも辿る)。
// フォルダの一覧取得は並列に行う (上限つき): 日付フォルダを
// 1つずつ FTP で辿るのが一番遅かったため。各一覧は自分の
// プールセッションで取る。
func galWalk(ip string) ([]galItem, error) {
	listDir := func(abs string) ([]galEntry, error) {
		s, release, err := galAcquire(ip)
		if err != nil {
			return nil, err
		}
		defer release()
		return s.list(abs)
	}
	return galWalkTree(listDir, galAlbumRoot)
}

func galWalkTree(listDir func(abs string) ([]galEntry, error), root string) ([]galItem, error) {
	var mu sync.Mutex
	var items []galItem
	var firstErr error
	sem := make(chan struct{}, 3)
	var wg sync.WaitGroup
	var rec func(abs, rel string, depth int)
	rec = func(abs, rel string, depth int) {
		defer wg.Done()
		mu.Lock()
		failed := firstErr != nil
		mu.Unlock()
		if failed {
			return
		}
		sem <- struct{}{}
		ents, err := listDir(abs)
		<-sem
		if err != nil {
			mu.Lock()
			if firstErr == nil {
				firstErr = err
			}
			mu.Unlock()
			return
		}
		for _, e := range ents {
			childRel := e.Name
			if rel != "" {
				childRel = rel + "/" + e.Name
			}
			if e.Dir {
				if depth < 4 {
					wg.Add(1)
					go rec(abs+"/"+e.Name, childRel, depth+1)
				}
				continue
			}
			if mt := galMediaType(e.Name); mt != "" {
				mu.Lock()
				items = append(items, galItem{
					Path:  childRel,
					Name:  e.Name,
					Type:  mt,
					Size:  e.Size,
					Taken: takenFromName(e.Name),
				})
				mu.Unlock()
			}
		}
	}
	wg.Add(1)
	rec(root, "", 0)
	wg.Wait()
	if firstErr != nil {
		return nil, firstErr
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Taken != items[j].Taken {
			return items[i].Taken > items[j].Taken // 新しい順
		}
		return items[i].Name > items[j].Name
	})
	return items, nil
}

// ---------- セッションのプール ----------

// リクエストのたびに接続とログインを繰り返すのがギャラリーの
// 主な待ち時間だったため、セッションは本体ごとにプールして再利用する。
// FTP の制御接続は厳密に逐次なので、プールのセッションは一度に
// 1リクエストだけが使う。プールが塞がっているリクエストは
// 自分専用の短命セッションを開く。
type galPoolSlot struct {
	mu   sync.Mutex // プールのセッション使用中は保持
	sess *galSession
	idle time.Time
}

var (
	galPoolMu    sync.Mutex
	galPoolSlots = map[string]*galPoolSlot{}
)

func galSlot(ip string) *galPoolSlot {
	galPoolMu.Lock()
	defer galPoolMu.Unlock()
	slot, ok := galPoolSlots[ip]
	if !ok {
		slot = &galPoolSlot{}
		galPoolSlots[ip] = slot
	}
	return slot
}

// galPoolAlive は、しばらく空いていたプールセッションを確認する。
// サーバーはアイドル接続を落とすため、まず NOOP で確かめる。
func galPoolAlive(s *galSession, idle time.Time) bool {
	if time.Since(idle) < 15*time.Second {
		return true
	}
	code, _ := s.cmd("NOOP")
	return code >= 200 && code < 300 && !s.broken
}

var galConnectFn = galConnect

// galAcquire は 1リクエスト分のセッションを返す。release は必ず
// 1回呼ぶ: 健康なセッションはプールに戻し、それ以外は閉じる。
func galAcquire(ip string) (*galSession, func(), error) {
	slot := galSlot(ip)
	if slot.mu.TryLock() {
		sess := slot.sess
		slot.sess = nil
		if sess != nil {
			// 接続時の期限がまだ効いているので更新する。
			sess.ctrl.SetDeadline(time.Now().Add(300 * time.Second))
			if sess.broken || !galPoolAlive(sess, slot.idle) {
				sess.close()
				sess = nil
			}
		}
		if sess == nil {
			var err error
			sess, err = galConnectFn(ip)
			if err != nil {
				slot.mu.Unlock()
				return nil, nil, err
			}
		}
		return sess, func() {
			if sess.broken {
				sess.close()
			} else {
				slot.sess = sess
				slot.idle = time.Now()
			}
			slot.mu.Unlock()
		}, nil
	}
	// プールが使用中: 専用セッション (release で閉じる)。
	sess, err := galConnectFn(ip)
	if err != nil {
		return nil, nil, err
	}
	return sess, func() { sess.close() }, nil
}

var galPrefetching sync.Map // ip をキーに先読み中を記録

// galPrefetch は一覧直後の最初のページ (30件) のサムネイルを
// 裏で温める。写真だけが対象。プール経由なので、ユーザーが
// 先に求めたサムネイルは自分のセッションで進み、待たされない。
func galPrefetch(ip string, items []galItem) {
	if _, busy := galPrefetching.LoadOrStore(ip, true); busy {
		return
	}
	defer galPrefetching.Delete(ip)
	n := 0
	for _, it := range items {
		if it.Type != "photo" {
			continue
		}
		if n >= 30 {
			break
		}
		n++
		thumbKey := ip + "|" + it.Path
		galThumbMu.Lock()
		_, cached := galThumbCache[thumbKey]
		galThumbMu.Unlock()
		if cached {
			continue
		}
		s, release, err := galAcquire(ip)
		if err != nil {
			return
		}
		_, err = galThumb(s, galAlbumRoot+"/"+it.Path, thumbKey)
		release()
		if err != nil {
			return // 本体が消えた。温めを止める
		}
	}
}

// galCleanRel は画面から渡された相対パスを検証する
// (外への参照を拒否し、結果はアルバムルートの下に収める)。
func galCleanRel(rel string) (string, bool) {
	rel = strings.ReplaceAll(rel, "\\", "/")
	for _, seg := range strings.Split(rel, "/") {
		if seg == ".." {
			return "", false
		}
	}
	c := path.Clean("/" + rel)
	if c == "/" {
		return "", false
	}
	return strings.TrimPrefix(c, "/"), true
}

// ---------- ダウンロード完了の追跡 ----------
// ダウンロードはリンク経由でブラウザ / DownloadManager が行うため、
// 画面は tok を付けて開始し、サーバー側の転送完了をポーリングで知る。

var (
	dlMu     sync.Mutex
	dlStates = map[string]string{} // tok -> run | done | err
)

func dlSet(tok, state string) {
	if tok == "" {
		return
	}
	dlMu.Lock()
	dlStates[tok] = state
	if len(dlStates) > 64 {
		for k := range dlStates {
			if k != tok {
				delete(dlStates, k)
				break
			}
		}
	}
	dlMu.Unlock()
}

func dlStatusHandler(w http.ResponseWriter, r *http.Request) {
	tok := r.URL.Query().Get("tok")
	dlMu.Lock()
	st, ok := dlStates[tok]
	dlMu.Unlock()
	if !ok {
		st = "none"
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"state": st})
}

// ---------- HTTP ハンドラ ----------

func connectErrCode(err error) (int, string) {
	if errors.Is(err, errGalNoAlbum) {
		return http.StatusBadGateway, errCodeNoFolder
	}
	return http.StatusBadGateway, errCodeConnect
}

func checkHandler(w http.ResponseWriter, r *http.Request) {
	ip := r.URL.Query().Get("ip")
	if !validIP(ip) {
		writeErr(w, http.StatusBadRequest, errCodeBadIP)
		return
	}
	s, err := galConnectFn(ip)
	if err != nil {
		c, code := connectErrCode(err)
		writeErr(w, c, code)
		return
	}
	s.close()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"ok": true})
}

func listHandler(w http.ResponseWriter, r *http.Request) {
	ip := r.URL.Query().Get("ip")
	if !validIP(ip) {
		writeErr(w, http.StatusBadRequest, errCodeBadIP)
		return
	}
	// 接続できるか (アルバムがあるか) を先に区別する: 一覧の失敗は
	// list コード、接続段階の失敗は connect / nofolder で返す。
	if _, release, err := galAcquire(ip); err != nil {
		c, code := connectErrCode(err)
		writeErr(w, c, code)
		return
	} else {
		release()
	}
	items, err := galWalk(ip)
	if err != nil {
		writeErr(w, http.StatusBadGateway, errCodeList)
		return
	}
	go galPrefetch(ip, items)
	if items == nil {
		items = []galItem{}
	}
	photos, videos := 0, 0
	for _, it := range items {
		if it.Type == "video" {
			videos++
		} else {
			photos++
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"items": items, "photos": photos, "videos": videos,
	})
}

// galSessionFor は 1リクエスト分のセッションと絶対パスを返す。
func galSessionFor(w http.ResponseWriter, r *http.Request) (*galSession, string, func(), bool) {
	q := r.URL.Query()
	ip := q.Get("ip")
	rel, ok := galCleanRel(q.Get("path"))
	if !validIP(ip) || !ok || galMediaType(rel) == "" {
		writeErr(w, http.StatusBadRequest, errCodeBadFile)
		return nil, "", nil, false
	}
	s, release, err := galAcquire(ip)
	if err != nil {
		c, code := connectErrCode(err)
		writeErr(w, c, code)
		return nil, "", nil, false
	}
	return s, galAlbumRoot + "/" + rel, release, true
}

func galContentType(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".mp4":
		return "video/mp4"
	}
	return "application/octet-stream"
}

func fileHandler(w http.ResponseWriter, r *http.Request) {
	s, abs, release, ok := galSessionFor(w, r)
	if !ok {
		return
	}
	defer release()
	name := path.Base(abs)
	isDl := r.URL.Query().Get("dl") == "1"
	tok := r.URL.Query().Get("tok")
	w.Header().Set("Content-Type", galContentType(name))
	if isDl {
		dlSet(tok, "run")
		w.Header().Set("Content-Disposition", "attachment; filename=\""+name+"\"")
	}
	// Range 対応 (動画再生のシーク): SIZE + REST を使う。
	var start, end int64 = 0, -1
	total, hasSize := s.size(abs)
	if rng := r.Header.Get("Range"); rng != "" && hasSize {
		if a, b, ok := parseRange(rng, total); ok {
			start, end = a, b
		}
	}
	if end >= 0 {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
		w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
		w.WriteHeader(http.StatusPartialContent)
	} else if hasSize {
		w.Header().Set("Content-Length", strconv.FormatInt(total, 10))
	}
	var dst io.Writer = w
	if end >= 0 {
		dst = &limitWriter{w: w, n: end - start + 1}
	}
	err := s.retr(abs, start, dst)
	if isDl {
		if err != nil {
			dlSet(tok, "err")
		} else {
			dlSet(tok, "done")
		}
	}
}

// galWriteZip はファイルを ZIP にして w へ流す。エントリは
// アルバム相対パス (フォルダ構成) のまま、無圧縮で格納する
// (写真と動画は元々圧縮済みの形式のため)。
func galWriteZip(w io.Writer, fetch func(rel string) ([]byte, error), rels []string) error {
	// 数件ずつ並列に取りながら、選択した順序でアーカイブに書く。
	type fetched struct {
		idx  int
		data []byte
		err  error
	}
	results := make(chan fetched, len(rels))
	slots := make(chan struct{}, 3)
	var wg sync.WaitGroup
	for i, rel := range rels {
		wg.Add(1)
		go func(idx int, rel string) {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			data, err := fetch(rel)
			results <- fetched{idx, data, err}
		}(i, rel)
	}
	go func() { wg.Wait(); close(results) }()
	zw := zip.NewWriter(w)
	pending := map[int]fetched{}
	for next := 0; next < len(rels); {
		f, ok := pending[next]
		if !ok {
			r, open := <-results
			if !open {
				return errors.New("gallery zip: fetchers stopped early")
			}
			pending[r.idx] = r
			continue
		}
		delete(pending, next)
		if f.err != nil {
			return f.err
		}
		fw, err := zw.CreateHeader(&zip.FileHeader{Name: rels[next], Method: zip.Store})
		if err != nil {
			return err
		}
		if _, err := fw.Write(f.data); err != nil {
			return err
		}
		next++
	}
	return zw.Close()
}

// zipHandler は選択されたファイルを 1つの ZIP で返す。
// パスは繰り返しパラメータ p で渡す。
func zipHandler(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ip := q.Get("ip")
	tok := q.Get("tok")
	if !validIP(ip) {
		writeErr(w, http.StatusBadRequest, errCodeBadIP)
		return
	}
	var rels []string
	seen := map[string]bool{}
	for _, p := range q["p"] {
		rel, ok := galCleanRel(p)
		if !ok || galMediaType(rel) == "" || seen[rel] {
			writeErr(w, http.StatusBadRequest, errCodeBadFile)
			return
		}
		seen[rel] = true
		rels = append(rels, rel)
	}
	if len(rels) == 0 || len(rels) > 200 {
		writeErr(w, http.StatusBadRequest, errCodeNoSel)
		return
	}
	if _, release, err := galAcquire(ip); err != nil {
		c, code := connectErrCode(err)
		writeErr(w, c, code)
		return
	} else {
		release()
	}
	dlSet(tok, "run")
	fetch := func(rel string) ([]byte, error) {
		fs, frelease, err := galAcquire(ip)
		if err != nil {
			return nil, err
		}
		defer frelease()
		var buf bytes.Buffer
		if err := fs.retr(galAlbumRoot+"/"+rel, 0, &buf); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", "attachment; filename=\"ns-gallery.zip\"")
	if err := galWriteZip(w, fetch, rels); err != nil {
		dlSet(tok, "err")
	} else {
		dlSet(tok, "done")
	}
}

// parseRange は "bytes=a-b" / "bytes=a-" / "bytes=-b" の
// 単一レンジを全体サイズに対して解釈する。
func parseRange(h string, total int64) (int64, int64, bool) {
	if !strings.HasPrefix(h, "bytes=") || total <= 0 {
		return 0, 0, false
	}
	spec := strings.TrimSpace(h[len("bytes="):])
	if strings.Contains(spec, ",") {
		return 0, 0, false // 単一レンジのみ
	}
	i := strings.Index(spec, "-")
	if i < 0 {
		return 0, 0, false
	}
	aStr, bStr := spec[:i], spec[i+1:]
	if aStr == "" { // 末尾からのレンジ
		n, err := strconv.ParseInt(bStr, 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, false
		}
		if n > total {
			n = total
		}
		return total - n, total - 1, true
	}
	a, err := strconv.ParseInt(aStr, 10, 64)
	if err != nil || a < 0 || a >= total {
		return 0, 0, false
	}
	b := total - 1
	if bStr != "" {
		b, err = strconv.ParseInt(bStr, 10, 64)
		if err != nil || b < a {
			return 0, 0, false
		}
		if b >= total {
			b = total - 1
		}
	}
	return a, b, true
}

type limitWriter struct {
	w io.Writer
	n int64
}

// Write は残り上限までを転送し、残りは黙って消費する
// (io.Copy が短い書き込みを見ないように)。
func (l *limitWriter) Write(p []byte) (int, error) {
	if l.n <= 0 {
		return len(p), nil
	}
	q := p
	if int64(len(q)) > l.n {
		q = q[:l.n]
	}
	n, err := l.w.Write(q)
	l.n -= int64(n)
	if err != nil {
		return n, err
	}
	return len(p), nil
}

// ---------- サムネイル ----------

var (
	galThumbMu    sync.Mutex
	galThumbCache = map[string][]byte{}
	galThumbOrder []string
)

// galThumb は写真の小さい JPEG を返し、メモリにキャッシュする。
func galThumb(s *galSession, abs, key string) ([]byte, error) {
	galThumbMu.Lock()
	if b, ok := galThumbCache[key]; ok {
		galThumbMu.Unlock()
		return b, nil
	}
	galThumbMu.Unlock()

	var buf bytes.Buffer
	if err := s.retr(abs, 0, &limitWriter{w: &buf, n: galFileMax}); err != nil {
		return nil, err
	}
	img, _, err := image.Decode(&buf)
	if err != nil {
		return nil, err
	}
	small := scaleToFit(img, galThumbMax)
	var out bytes.Buffer
	if err := jpeg.Encode(&out, small, &jpeg.Options{Quality: 80}); err != nil {
		return nil, err
	}
	b := out.Bytes()
	galThumbMu.Lock()
	galThumbCache[key] = b
	galThumbOrder = append(galThumbOrder, key)
	for len(galThumbOrder) > 120 { // 最大で約120枚まで保持
		delete(galThumbCache, galThumbOrder[0])
		galThumbOrder = galThumbOrder[1:]
	}
	galThumbMu.Unlock()
	return b, nil
}

// scaleToFit は両辺が max 以下になるよう縮小する (双線形)。
// 元々小さい画像はそのまま返す。
func scaleToFit(img image.Image, max int) image.Image {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= max && h <= max {
		return img
	}
	nw, nh := w, h
	if w >= h {
		nw, nh = max, h*max/w
	} else {
		nw, nh = w*max/h, max
	}
	if nh < 1 {
		nh = 1
	}
	if nw < 1 {
		nw = 1
	}
	src := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(src, src.Bounds(), img, b.Min, draw.Src)
	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	for y := 0; y < nh; y++ {
		fy := (float64(y)+0.5)*float64(h)/float64(nh) - 0.5
		y0 := int(fy)
		if y0 < 0 {
			y0, fy = 0, 0
		}
		y1 := y0 + 1
		if y1 >= h {
			y1 = h - 1
		}
		ty := fy - float64(int(fy))
		if y0 == y1 {
			ty = 0
		}
		for x := 0; x < nw; x++ {
			fx := (float64(x)+0.5)*float64(w)/float64(nw) - 0.5
			x0 := int(fx)
			if x0 < 0 {
				x0, fx = 0, 0
			}
			x1 := x0 + 1
			if x1 >= w {
				x1 = w - 1
			}
			tx := fx - float64(int(fx))
			if x0 == x1 {
				tx = 0
			}
			dst.Set(x, y, bilerp(src, x0, y0, x1, y1, tx, ty))
		}
	}
	return dst
}

func bilerp(src *image.RGBA, x0, y0, x1, y1 int, tx, ty float64) color.RGBA {
	c00 := src.RGBAAt(x0, y0)
	c10 := src.RGBAAt(x1, y0)
	c01 := src.RGBAAt(x0, y1)
	c11 := src.RGBAAt(x1, y1)
	mix := func(a, b, c, d uint8) uint8 {
		top := float64(a)*(1-tx) + float64(b)*tx
		bot := float64(c)*(1-tx) + float64(d)*tx
		return uint8(top*(1-ty) + bot*ty + 0.5)
	}
	return color.RGBA{
		R: mix(c00.R, c10.R, c01.R, c11.R),
		G: mix(c00.G, c10.G, c01.G, c11.G),
		B: mix(c00.B, c10.B, c01.B, c11.B),
		A: 255,
	}
}

func thumbHandler(w http.ResponseWriter, r *http.Request) {
	s, abs, release, ok := galSessionFor(w, r)
	if !ok {
		return
	}
	defer release()
	if galMediaType(abs) != "photo" {
		http.NotFound(w, r)
		return
	}
	q := r.URL.Query()
	key := q.Get("ip") + "|" + q.Get("path")
	b, err := galThumb(s, abs, key)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Write(b)
}
