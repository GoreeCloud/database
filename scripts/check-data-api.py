#!/usr/bin/env python3
"""Uses the running data API the way a program does, and says whether everything answers.

It signs in to GoreeCloud Identity as database-check, adds one made-up row,
changes it, removes it again, and tries what must be refused. Made-up data only.

  scripts/check-data-api.py [--home DIR] [--client-key FILE] [--project NAME] [--table NAME]

DIR/config/api.json names the Identity address. DIR/check/database-check.key is
this program's private key. The API's container cannot see that folder.
"""
import argparse
import http.client
import json
import os
from pathlib import Path
import socket
import ssl
import stat
import subprocess
import sys
import urllib.parse
import uuid

PROGRAM = "database-check"
READ, WRITE = "database.rows.read", "database.rows.write"
FORM = {"Content-Type": "application/x-www-form-urlencoded"}


def fail(text):
    sys.exit("check-data-api: " + text)


def sign_in(issuer, client_key, key, scopes, connect=None):
    """An access token for this program. Only the program's own key can get one."""
    at = urllib.parse.urlsplit(issuer)
    proof = subprocess.run([str(client_key), "proof", "--key", str(key), "--client", PROGRAM, "--issuer", issuer],
                           capture_output=True, text=True, timeout=30, check=True).stdout.strip()
    line = (connect or (lambda host: http.client.HTTPSConnection(host, timeout=20, context=ssl.create_default_context())))(at.netloc)
    try:
        line.request("POST", at.path + "/protocol/openid-connect/token", urllib.parse.urlencode({
            "grant_type": "client_credentials", "scope": " ".join(scopes), "client_id": PROGRAM, "client_assertion": proof,
            "client_assertion_type": "urn:ietf:params:oauth:client-assertion-type:jwt-bearer"}), FORM)
        answer = line.getresponse()
        body = answer.read(1 << 20)
    finally:
        line.close()
    if answer.status != 200:
        fail(f"Identity refused this program: {answer.status}")
    return json.loads(body)["access_token"]


class Private(http.client.HTTPConnection):
    """The API answers only on a socket in a private folder."""

    def __init__(self, path):
        super().__init__("database", timeout=30)
        self.path = str(path)

    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX)
        self.sock.settimeout(self.timeout)
        self.sock.connect(self.path)


def check(home, client_key, project, table, connect=None):
    home = Path(home)
    key = home / "check" / (PROGRAM + ".key")
    for path in (key, home / "config/api.json"):
        if not path.is_file():
            fail(f"there is no {path}")
        if stat.S_IMODE(path.stat().st_mode) & 0o077:
            fail(f"others can read {path}")
    issuer = json.loads((home / "config/api.json").read_text(encoding="utf-8"))["issuer"]
    rows, mine, listed = f"/v1/{project}/{table}", str(uuid.uuid4()), str(uuid.uuid4())

    def ask(method, path, token=None, body=None, version=None):
        line = Private(home / "socket/api.sock")
        headers = {**({"Authorization": "Bearer " + token} if token else {}), **({"Content-Type": "application/json"} if body else {}),
                   **({"If-Match": version} if version else {})}
        try:
            line.request(method, path, json.dumps(body) if body else None, headers)
            answer = line.getresponse()
            return answer.status, answer.getheader("ETag"), answer.read(8 << 20)
        finally:
            line.close()

    def expect(what, wanted, answer):
        if answer[0] != wanted:
            fail(f"PROBLEM: {what}: {answer[0]} instead of {wanted}")
        print("fine:", what)
        return answer

    expect("nobody gets in without a sign-in", 401, ask("GET", rows))
    expect("a made-up sign-in is refused", 401, ask("GET", rows, "a.b.c"))
    reader = sign_in(issuer, client_key, key, [READ], connect)
    writer = sign_in(issuer, client_key, key, [READ, WRITE], connect)
    expect("a program that may only read cannot write", 403, ask("POST", rows, reader, {"id": mine, "title": "made-up check"}))
    _, _, body = expect("it sees no rows of other people", 200, ask("GET", rows, reader))
    if json.loads(body)["rows"]:
        fail("PROBLEM: rows are left from an earlier check, or belong to someone else")
    expect("a project that is not in the settings does not exist for it", 404, ask("GET", f"/v1/not_shared_here/{table}", writer))
    try:
        _, version, _ = expect("it adds a row", 201, ask("POST", rows, writer, {"id": mine, "title": "made-up check"}))
        _, _, body = expect("it changes its row", 200, ask("PATCH", f"{rows}/{mine}", writer, {"title": "made-up check, changed"}, version))
        if json.loads(body)["title"] != "made-up check, changed":
            fail("PROBLEM: the change was not kept")
        expect("a second change that is based on the old version is refused", 412, ask("PATCH", f"{rows}/{mine}", writer, {"title": "too late"}, version))
        _, _, body = expect("it sends a list of changes", 200, ask("POST", rows, writer, [
            {"add": {"id": listed, "title": "made-up list"}},
            {"change": listed, "expect": {"title": "something else"}, "set": {"title": "too late"}},
            {"remove": listed, "expect": {"title": "made-up list"}}]))
        if [one["status"] for one in json.loads(body)["results"]] != [201, 412, 204]:
            fail("PROBLEM: the results of the list are not 201, 412 and 204")
        print("fine: each change of the list has its own result")
    finally:
        ask("DELETE", f"{rows}/{listed}", writer, version="*")  # Only there if something went wrong.
        gone = ask("DELETE", f"{rows}/{mine}", writer, version="*")
    expect("it removes its row", 204, gone)
    expect("the row is gone", 404, ask("GET", f"{rows}/{mine}", reader))
    print("OK. The data API answers, and refuses what it must.")


def main():
    os.umask(0o077)
    base = Path.home() / ".local/share/goreecloud"
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--home", type=Path, default=base / "database-api")
    parser.add_argument("--client-key", type=Path, default=base / "identity/bin/client-key", help="Identity's program for keys")
    parser.add_argument("--project", default="family_notes")
    parser.add_argument("--table", default="note")
    args = parser.parse_args()
    try:
        check(args.home, args.client_key, args.project, args.table)
    except (OSError, http.client.HTTPException, subprocess.SubprocessError) as problem:
        fail(f"PROBLEM: {type(problem).__name__}")


if __name__ == "__main__":
    main()
