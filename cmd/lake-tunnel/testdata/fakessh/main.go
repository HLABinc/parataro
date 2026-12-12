// fakessh はテストで `ssh nas` の代わりに動く。引数は無視し、環境変数の宛先へ中継する。
//
//	FAKE_SSH_ECHO_ADDR: 中継先(テストの echo サーバ)
//	FAKE_SSH_LOG: 引数と自分の PID を書き出すディレクトリ
//	FAKE_SSH_EXIT_AFTER_MS: 指定ミリ秒後に何もせず終わる(リモート側から閉じる場合の再現)
package main

import (
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func main() {
	if dir := os.Getenv("FAKE_SSH_LOG"); dir != "" {
		_ = os.WriteFile(filepath.Join(dir, "args"), []byte(strings.Join(os.Args[1:], "\n")+"\n"), 0o600)
		_ = os.WriteFile(filepath.Join(dir, "pid"), []byte(strconv.Itoa(os.Getpid())), 0o600)
	}
	if ms, _ := strconv.Atoi(os.Getenv("FAKE_SSH_EXIT_AFTER_MS")); ms > 0 {
		time.Sleep(time.Duration(ms) * time.Millisecond)
		return
	}
	conn, err := net.Dial("tcp", os.Getenv("FAKE_SSH_ECHO_ADDR"))
	if err != nil {
		os.Exit(1)
	}
	go func() {
		_, _ = io.Copy(conn, os.Stdin)
		_ = conn.(*net.TCPConn).CloseWrite()
	}()
	_, _ = io.Copy(os.Stdout, conn)
}
