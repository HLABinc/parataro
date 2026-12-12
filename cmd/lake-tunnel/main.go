// lake-tunnel は Mac から NAS の lake-mcp へ届く口を開ける。
// NAS の sshd は TCP 転送を禁じているので、接続ごとに `ssh nas python3 -c <中継>` を張り、
// 標準入出力を lake-mcp(askbot-net 上)に中継する。NAS には何も置かず、設定も変えない。
// 待ち受けは 127.0.0.1 だけ。gateway は Colima のコンテナから host.docker.internal で届く。
package main

import (
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	defaultListen = "127.0.0.1:18130"
	// shortcut: lake-mcp のコンテナ IP を直書き。NAS 再起動で変わる(NAS に移したらコンテナ名で引く)
	defaultTarget  = "172.18.0.3:8130"
	defaultSSHHost = "nas"
)

// relayTemplate は NAS 側で動く中継。ssh のシェルを通しても崩れないよう base64 で渡す。
const relayTemplate = `
import socket,sys,threading
s=socket.create_connection((%q,%d))
def up():
    while True:
        b=sys.stdin.buffer.read1(65536)
        if not b: s.shutdown(socket.SHUT_WR); return
        s.sendall(b)
threading.Thread(target=up,daemon=True).start()
while True:
    b=s.recv(65536)
    if not b: break
    sys.stdout.buffer.write(b); sys.stdout.buffer.flush()
`

type config struct {
	listen, target, sshHost, sshPath string
	relay                            string
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// relayScript は転送先を埋め込んだ中継スクリプトを返す。転送先は host:port だけを受け付ける。
func relayScript(target string) (string, error) {
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		return "", err
	}
	p, err := strconv.Atoi(port)
	if err != nil || p <= 0 || p > 65535 {
		return "", fmt.Errorf("port must be a number: %q", port)
	}
	return fmt.Sprintf(relayTemplate, host, p), nil
}

// limitedWriter は ssh の stderr を少しだけ残す。空だと理由が分からない失敗になる。
type limitedWriter struct{ buf []byte }

func (w *limitedWriter) Write(p []byte) (int, error) {
	const max = 512
	if room := max - len(w.buf); room > 0 {
		w.buf = append(w.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

func (w *limitedWriter) firstLine() string {
	line, _, _ := strings.Cut(strings.TrimSpace(string(w.buf)), "\n")
	return line
}

func handle(conn net.Conn, cfg config) {
	defer conn.Close()
	peer := conn.RemoteAddr()
	code := base64.StdEncoding.EncodeToString([]byte(cfg.relay))
	cmd := exec.Command(cfg.sshPath, "-o", "BatchMode=yes", "-o", "LogLevel=ERROR", cfg.sshHost,
		`python3 -c "import base64;exec(base64.b64decode('`+code+`'))"`)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		log.Printf("%s: %v", peer, err)
		return
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		log.Printf("%s: %v", peer, err)
		return
	}
	var sshErr limitedWriter
	cmd.Stderr = &sshErr
	if err := cmd.Start(); err != nil {
		log.Printf("%s: cannot start ssh: %v", peer, err)
		return
	}
	live.Store(cmd.Process, struct{}{})
	defer live.Delete(cmd.Process)
	log.Printf("connection from %s", peer)

	// 上り: 相手が送り終えたら ssh に EOF を渡すだけ。下りはそのまま生きている(半閉じ)
	up := make(chan struct{})
	go func() {
		defer close(up)
		io.Copy(stdin, conn)
		_ = stdin.Close()
	}()

	// 下り: ssh の出力が尽きたら相手にも EOF を返す
	n, _ := io.Copy(conn, stdout)
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
	// どちらかが閉じたら ssh は残さない
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	_ = conn.Close() // 上りの写しを止める
	<-up
	// 中継できていれば ssh の stderr は切断時の雑音(リモート側の終了時エラー)なので出さない
	if n == 0 {
		if msg := sshErr.firstLine(); msg != "" {
			log.Printf("%s: ssh: %s", peer, msg)
		}
	}
}

func serve(ln net.Listener, cfg config) {
	log.Printf("lake tunnel: %s -> ssh %s %s", ln.Addr(), cfg.sshHost, cfg.target)
	for {
		conn, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			log.Printf("accept: %v", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		inflight.Add(1)
		go func() {
			defer inflight.Done()
			handle(conn, cfg)
		}()
	}
}

// live holds the running ssh children so a stop (SIGTERM) can kill them instead of orphaning them.
var (
	live     sync.Map // *os.Process
	inflight sync.WaitGroup
)

func killAll() {
	live.Range(func(p, _ any) bool {
		_ = p.(*os.Process).Kill()
		return true
	})
	inflight.Wait()
}

func main() {
	cfg := config{
		listen:  envOr("LAKE_TUNNEL_LISTEN", defaultListen),
		target:  envOr("LAKE_TUNNEL_TARGET", defaultTarget),
		sshHost: envOr("LAKE_TUNNEL_SSH_HOST", defaultSSHHost),
		sshPath: envOr("LAKE_TUNNEL_SSH", "ssh"),
	}
	flag.StringVar(&cfg.listen, "listen", cfg.listen, "待ち受けアドレス")
	flag.StringVar(&cfg.target, "target", cfg.target, "NAS 側の中継先 host:port")
	flag.StringVar(&cfg.sshHost, "ssh-host", cfg.sshHost, "ssh の接続先(~/.ssh/config の Host)")
	flag.StringVar(&cfg.sshPath, "ssh", cfg.sshPath, "ssh の実行ファイル")
	flag.Parse()

	relay, err := relayScript(cfg.target)
	if err != nil {
		log.Fatalf("target: %v", err)
	}
	cfg.relay = relay

	ln, err := net.Listen("tcp", cfg.listen)
	if err != nil {
		log.Fatalf("listen: %v", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	serve(ln, cfg)
	killAll()
}
