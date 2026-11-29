"""Mac から NAS の lake-mcp に届く口を開く(試験用)。

NAS の sshd は TCP 転送を禁じているので、接続ごとに `ssh nas python3 -c <中継>` を張り、
標準入出力を lake-mcp(askbot-net 上)に中継する。NAS には何も置かず、設定も変えない。
  python3 bin/lake-tunnel.py [listen_port] [target_host:port]
shortcut: 接続ごとに ssh を1本張る。試験の負荷なら足りる。NAS に移したら不要(同じネットワークから直接つなぐ)。
"""

import base64
import socket
import subprocess
import sys
import threading

PORT = int(sys.argv[1]) if len(sys.argv) > 1 else 18130
# shortcut: lake-mcp のコンテナ IP を直書き。NAS 再起動で変わる(2026-11-29 に .2 → .3)。NAS に移したらコンテナ名で引く
TARGET = sys.argv[2] if len(sys.argv) > 2 else "172.18.0.3:8130"
HOST, TPORT = TARGET.split(":")

RELAY = f"""
import socket,sys,threading
s=socket.create_connection(({HOST!r},{int(TPORT)}))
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
"""


def handle(conn: socket.socket) -> None:
    code = base64.b64encode(RELAY.encode()).decode()  # リモートのシェルを通しても崩れないように
    cmd = f"python3 -c \"import base64;exec(base64.b64decode('{code}'))\""
    p = subprocess.Popen(["ssh", "-o", "BatchMode=yes", "-o", "LogLevel=ERROR", "nas", cmd],
                         stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)

    def up():
        try:
            while b := conn.recv(65536):
                p.stdin.write(b)
                p.stdin.flush()
        except OSError:
            pass
        finally:
            try:
                p.stdin.close()
            except OSError:
                pass
    threading.Thread(target=up, daemon=True).start()
    try:
        while b := p.stdout.read1(65536):
            conn.sendall(b)
    except OSError:
        pass
    finally:
        conn.close()
        p.kill()


srv = socket.create_server(("127.0.0.1", PORT))
print(f"lake tunnel: 127.0.0.1:{PORT} -> nas {TARGET}", flush=True)
while True:
    c, _ = srv.accept()
    threading.Thread(target=handle, args=(c,), daemon=True).start()
