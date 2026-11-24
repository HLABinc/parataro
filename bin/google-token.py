#!/usr/bin/env python3
"""Google access token for the bot user only (smkt.concierge).

  google-token.py           print a 1-hour token (manual checks on the Mac)
  google-token.py serve N   token service on port N for the sandbox (runs in its own container)

The service-account key can impersonate anyone in the domain (domain-wide
delegation), so the subject is fixed here and never taken from requests/args/env.
Only this process reads the key; the sandbox only ever receives tokens.
"""
import base64, json, os, subprocess, sys, tempfile, threading, time, urllib.error, urllib.parse, urllib.request

SUBJECT = "smkt.concierge@hlab.college"
SCOPES = " ".join("https://www.googleapis.com/auth/" + s for s in ("drive", "documents", "spreadsheets", "calendar"))
KEY = os.environ.get("PARATARO_GOOGLE_KEY") or os.path.join(
    os.path.dirname(os.path.abspath(__file__)), "..", "run", "home", "secrets", "google-sa.json")


def b64(b):
    return base64.urlsafe_b64encode(b).rstrip(b"=")


def mint():
    """Return (access_token, expires_at)."""
    sa = json.load(open(KEY))
    now = int(time.time())
    head = b64(json.dumps({"alg": "RS256", "typ": "JWT", "kid": sa["private_key_id"]}).encode())
    claims = b64(json.dumps({"iss": sa["client_email"], "sub": SUBJECT, "scope": SCOPES,
                             "aud": sa["token_uri"], "iat": now, "exp": now + 3600}).encode())
    signing_input = head + b"." + claims
    fd, keyfile = tempfile.mkstemp()  # mode 600, removed right after signing
    try:
        os.write(fd, sa["private_key"].encode()); os.close(fd)
        sig = subprocess.run(["openssl", "dgst", "-sha256", "-sign", keyfile],
                             input=signing_input, capture_output=True, check=True).stdout
    finally:
        os.unlink(keyfile)
    body = urllib.parse.urlencode({"grant_type": "urn:ietf:params:oauth:grant-type:jwt-bearer",
                                   "assertion": (signing_input + b"." + b64(sig)).decode()}).encode()
    try:
        resp = json.load(urllib.request.urlopen(sa["token_uri"], body, timeout=20))
    except urllib.error.HTTPError as e:
        raise RuntimeError(f"token error {e.code}: {e.read().decode()[:300]}")
    return resp["access_token"], now + int(resp.get("expires_in", 3600))


def serve(port):
    from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
    lock, cache = threading.Lock(), {"token": None, "exp": 0}

    class H(BaseHTTPRequestHandler):
        def do_GET(self):
            if self.path != "/token":
                return self.send_error(404)
            try:
                with lock:  # 10 minutes of margin so a long gws call never holds an expired token
                    if time.time() > cache["exp"] - 600:
                        cache["token"], cache["exp"] = mint()
                    token = cache["token"]
            except Exception as e:
                body, code = f"google token unavailable: {e}".encode(), 503
            else:
                body, code = token.encode(), 200
            self.send_response(code)
            self.send_header("Content-Type", "text/plain")
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, fmt, *a):
            sys.stderr.write("%s %s\n" % (time.strftime("%F %T"), fmt % a))

    ThreadingHTTPServer(("0.0.0.0", port), H).serve_forever()


if __name__ == "__main__":
    if sys.argv[1:2] == ["serve"]:
        serve(int(sys.argv[2]))
    else:
        try:
            print(mint()[0])
        except RuntimeError as e:
            sys.exit(str(e))
