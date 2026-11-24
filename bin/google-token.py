#!/usr/bin/env python3
"""Print a 1-hour Google access token for the bot user only.

The service-account key can impersonate anyone in the domain (domain-wide
delegation), so the subject is fixed here and never taken from arguments/env.
"""
import base64, json, os, subprocess, sys, tempfile, time, urllib.parse, urllib.request

SUBJECT = "smkt.concierge@hlab.college"
SCOPES = " ".join("https://www.googleapis.com/auth/" + s for s in ("drive", "documents", "spreadsheets", "calendar"))
KEY = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "run", "home", "secrets", "google-sa.json")


def b64(b):
    return base64.urlsafe_b64encode(b).rstrip(b"=")


def main():
    sa = json.load(open(KEY))
    now = int(time.time())
    head = b64(json.dumps({"alg": "RS256", "typ": "JWT", "kid": sa["private_key_id"]}).encode())
    claims = b64(json.dumps({"iss": sa["client_email"], "sub": SUBJECT, "scope": SCOPES,
                             "aud": sa["token_uri"], "iat": now, "exp": now + 3600}).encode())
    signing_input = head + b"." + claims
    fd, keyfile = tempfile.mkstemp(dir=os.path.dirname(KEY))  # mode 600, beside the key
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
        sys.exit(f"token error {e.code}: {e.read().decode()[:300]}")
    print(resp["access_token"])


if __name__ == "__main__":
    main()
