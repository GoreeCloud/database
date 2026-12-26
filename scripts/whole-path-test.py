#!/usr/bin/env python3
"""Runs the data API in its container against a real installation of GoreeCloud Identity.

Everything is disposable: Identity in production mode with MariaDB, its entrance,
the web server version that GoreeCloud runs, a PostgreSQL engine, and the API.
Made-up data only. Every name differs from a real installation's, so this can run
beside one. scripts/whole-path-test.sh starts it.
"""
from concurrent.futures import ThreadPoolExecutor
import contextlib
import http.client
import importlib
import importlib.util
import io
import json
import os
from pathlib import Path
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import time
import urllib.parse
import uuid

ROOT = Path(__file__).resolve().parents[1]
SOURCE, ARCHIVE = (Path(os.environ[n]).resolve() for n in ("GC_IDENTITY_SOURCE", "GC_IDENTITY_ARCHIVE"))
NAMES = {"goreecloud-identity": "gcdb-path", "goreecloud/identity": "goreecloud/gcdb-path", "identity-rehearsal": "gcdb-path-test", "10.213.": "10.215."}
PROJECT, API = "family_path", "gcdb-path-api"
SCHEMA = """CREATE TABLE app.note (
  id uuid PRIMARY KEY DEFAULT uuidv7(), title text NOT NULL,
  owner text NOT NULL DEFAULT current_setting('gc.caller', true));
CREATE INDEX note_owner ON app.note (owner, id);
ALTER TABLE app.note ENABLE ROW LEVEL SECURITY;
CREATE POLICY own ON app.note TO gc_{0}_api USING (owner = current_setting('gc.caller', true)) WITH CHECK (owner = current_setting('gc.caller', true));
GRANT SELECT, INSERT (id, title), UPDATE (title), DELETE ON app.note TO gc_{0}_api;
"""


def passed(text):
    print("PASS " + text, flush=True)


def run(*args, **kwargs):
    done = subprocess.run([str(a) for a in args], capture_output=True, text=True, timeout=900, **kwargs)
    assert done.returncode == 0, (args[:3], done.stdout[-800:], done.stderr[-1500:])
    return done.stdout.strip()


def renamed_identity(work):
    """A copy of Identity's installer under names that nothing else uses."""
    copy = work / "identity"
    for part in ("deploy", "integrations", "tools"):
        shutil.copytree(SOURCE / part, copy / part, ignore=shutil.ignore_patterns("node_modules", "__pycache__"))
    for path in (copy / "deploy").rglob("*"):
        if path.suffix in (".py", ".yaml", ".caddy"):
            text = path.read_text()
            for old, new in NAMES.items():
                text = text.replace(old, new)
            path.write_text(text)
    build = {"env": {**os.environ, "CGO_ENABLED": "0", "GOWORK": "off"}}
    run("go", "build", "-trimpath", "-o", work / "entrance", ".", cwd=SOURCE / "deploy/entrance", **build)
    run("go", "build", "-trimpath", "-o", work / "client-key", "./cmd/client-key", cwd=SOURCE / "integrations/oidc/accesstoken", **build)
    sys.path.insert(0, str(copy / "deploy"))
    rehearse = importlib.import_module("rehearse")
    assert rehearse.identity.PROJECT == "gcdb-path" and "gcdb-path" in str(rehearse.identity.HOME) and not rehearse.identity.HOME.exists()
    rehearse.identity.library()
    return rehearse


def web_line(web, host):
    """The test's web server, under Identity's own name."""
    line = http.client.HTTPConnection(host)
    line.sock = web.connect(web.services, host)
    return line


class Socket(http.client.HTTPConnection):
    def __init__(self, path):
        super().__init__("database", timeout=30)
        self.path = str(path)

    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX)
        self.sock.settimeout(self.timeout)
        self.sock.connect(self.path)


def check_script():
    """scripts/check-data-api.py, which a person runs beside a real installation."""
    spec = importlib.util.spec_from_file_location("check_data_api", ROOT / "scripts/check-data-api.py")
    script = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(script)
    return script


def main():
    engine = os.environ["GC_DATABASE_TEST_ENGINE"]
    work = Path(tempfile.mkdtemp(prefix="gcdb-path."))
    r = renamed_identity(work)
    identity = r.identity
    home = work / "api"
    (home / "config").mkdir(parents=True, mode=0o700)
    settings = {**os.environ, "GC_API_HOME": str(home), "GC_ENGINE_SOCKET": json.loads(Path(engine).read_text())["host"],
                "GC_IDENTITY_NETWORK": identity.SERVICES, "GC_API_IMAGE": API + ":test", "COMPOSE_PROJECT_NAME": API}
    container = API + "-api-1"

    def tool(command, *args):
        return run(work / "gc-database", command, "--engine", engine, *args)

    def token_from(client, scope):
        issuer = f"https://{r.HOST}{r.AT}"
        proof = run(work / "client-key", "proof", "--key", work / (client + ".key"), "--client", client, "--issuer", issuer)
        form = urllib.parse.urlencode({"grant_type": "client_credentials", "scope": scope, "client_id": client, "client_assertion": proof,
                                       "client_assertion_type": "urn:ietf:params:oauth:client-assertion-type:jwt-bearer"})
        status, _, body = web.ask(r.AT + "/protocol/openid-connect/token", "POST", form, {"Content-Type": "application/x-www-form-urlencoded"}, web.services)
        assert status == 200, (status, body[:300])
        return json.loads(body)["access_token"]

    def ask(method, path, token=None, body=None):
        line = Socket(home / "socket/api.sock")
        try:
            line.request(method, path, body and json.dumps(body), {**({"Authorization": "Bearer " + token} if token else {}), **({"Content-Type": "application/json"} if body else {})})
            answer = line.getresponse()
            return answer.status, answer.read().decode()
        finally:
            line.close()

    def healthy(limit=60):
        for _ in range(limit * 4):
            if run("docker", "inspect", "-f", "{{.State.Health.Status}} {{.State.Running}}", container) == "healthy true":
                return
            time.sleep(0.25)
        raise AssertionError(run("docker", "logs", "--tail", "20", container))

    try:
        # The project, with one shared table.
        run("go", "build", "-trimpath", "-o", work / "gc-database", "./cmd/gc-database", cwd=ROOT)
        tool("init")
        tool("provision", "--operation", uuid.uuid4(), PROJECT)
        (work / "migrations").mkdir()
        (work / "migrations/0001_note.sql").write_text(SCHEMA.format(PROJECT))
        tool("migrate", "--operation", uuid.uuid4(), "--dir", work / "migrations", PROJECT)
        tool("issue", "--role", "api", "--output", home / "config/login.json", PROJECT)

        # Identity, installed as its guide says, and the web server in front of it.
        r.tool("install", "--host", r.HOST, "--identity-zip", ARCHIVE, "--client-key", work / "client-key", "--entrance", work / "entrance", source=True)
        r.tool("start")
        folder = work / "web"
        folder.mkdir()
        web = r.WebServer(folder)
        from service_access import build_service_client
        scopes, workers = ["database.rows.read", "database.rows.write"], [f"path-worker-{n}" for n in range(8)]
        public = {c: json.loads(run(work / "client-key", "new", "--out", work / (c + ".key"))) for c in ["database-api", "database-check", *workers]}

        # The API and one test program, registered the way that Identity's guide says.
        (work / "public").mkdir()
        for client in ("database-api", "database-check"):
            (work / "public" / (client + ".json")).write_text(json.dumps(public[client]))
        r.tool("connect", "database", "--keys", work / "public", "--yes")
        assert "GoreeCloud Database for programs" in r.tool("check")
        passed("Identity's own installer registers the API and one test program, and its check accepts them")
        (home / "check").mkdir(mode=0o700)
        shutil.copyfile(work / "database-check.key", home / "check/database-check.key")
        (home / "check/database-check.key").chmod(0o600)

        # Eight more programs, only for this test.
        with identity.full_access() as admin:
            space = "/" + identity.SPACE
            for record in (build_service_client(w, scopes, public[w]) for w in workers):
                admin(space + "/clients", payload={**record, "enabled": True}, expected=(201,))
            shutil.copyfile(work / "database-api.key", home / "config/identity.key")
            (home / "config/authority.pem").write_text(run("docker", "exec", r.WEB, "cat", "/data/caddy/pki/authorities/local/root.crt") + "\n")
            (home / "config/api.json").write_text(json.dumps({
                "environment": "synthetic-development", "socket": "/run/api/api.sock", "issuer": f"https://{r.HOST}{r.AT}", "key_file": "/config/identity.key",
                "ca_file": "/config/authority.pem", "projects": {PROJECT: {"credential_file": "/config/login.json", "clients": {w: "service" for w in ["database-check", *workers]}}}}))
            for path in (home / "config").iterdir():
                path.chmod(0o600)

            print(run(ROOT / "scripts/start-data-api.sh", env=settings))
            tokens = {w: token_from(w, " ".join(scopes)) for w in workers}
            rows, first, second = f"/v1/{PROJECT}/note", workers[0], workers[1]
            assert ask("GET", rows)[0] == 401
            assert ask("POST", rows, tokens[first], {"title": "made up"})[0] == 201
            status, body = ask("GET", rows, tokens[first])
            assert status == 200 and [x["title"] for x in json.loads(body)["rows"]] == ["made up"], (status, body)
            assert json.loads(ask("GET", rows, tokens[second])[1])["rows"] == []
            passed("a service signs in, and reads and writes only its own rows, through Identity's own installation")

            said = io.StringIO()
            with contextlib.redirect_stdout(said):
                check_script().check(home, work / "client-key", PROJECT, "note", lambda host: web_line(web, host))
            assert said.getvalue().endswith("OK. The data API answers, and refuses what it must.\n"), said.getvalue()
            with contextlib.redirect_stdout(io.StringIO()):
                try:
                    check_script().check(home, work / "client-key", "nobody", "note", lambda host: web_line(web, host))
                except SystemExit as stop:
                    assert "PROBLEM" in str(stop) and "404" in str(stop), stop
                else:
                    raise AssertionError("the check passed without a project")
            passed("the check for a real installation passes here, and reports a missing project")

            # 100 requests a second for 20 seconds, from eight programs. Each needs one check at Identity.
            began = time.monotonic()

            def one(n):
                time.sleep(max(0, began + n / 100 - time.monotonic()))
                return ask("GET", rows, tokens[workers[n % 8]])[0]
            with ThreadPoolExecutor(32) as pool:
                answers = list(pool.map(one, range(2000)))
            rate = 2000 / (time.monotonic() - began)
            assert answers.count(200) == 2000 and rate > 90, ({a: answers.count(a) for a in set(answers)}, rate)
            passed(f"{rate:.0f} requests a second for 20 seconds are all answered")

            shape = json.loads(run("docker", "inspect", container))[0]
            assert list(shape["NetworkSettings"]["Networks"]) == [identity.SERVICES] and not any(shape["NetworkSettings"]["Ports"].values())
            assert shape["HostConfig"]["ReadonlyRootfs"] and shape["HostConfig"]["CapDrop"] == ["ALL"]
            log = run("docker", "logs", container)
            assert not any(secret in log for secret in ("eyJ", "made up", json.loads((home / "config/login.json").read_text())["password"]))
            passed("the container has one private network, no port, a read-only file system and a log without secrets")

            tool("renew", "--role", "api", "--output", home / "config/login.json", PROJECT)
            assert ask("GET", rows, tokens[first])[0] == 200
            os.kill(shape["State"]["Pid"], signal.SIGKILL)
            time.sleep(1)
            healthy()
            assert ask("GET", rows, tokens[first])[0] == 200
            run("docker", "network", "disconnect", identity.SERVICES, container)
            assert ask("GET", rows, tokens[first])[0] == 503, "answered without asking Identity"
            run("docker", "network", "connect", identity.SERVICES, container)
            for _ in range(40):
                if ask("GET", rows, tokens[first])[0] == 200:
                    break
                time.sleep(0.5)
            else:
                raise AssertionError("did not recover")
            passed("its login is renewed, it comes back after a crash, and it refuses everyone while Identity is out of reach")

            found, = json.loads(admin(f"{space}/clients?clientId={first}"))
            admin(f"{space}/clients/{found['id']}", method="PUT", payload={**found, "enabled": False}, expected=(204,))
            assert ask("GET", rows, tokens[first])[0] == 401 and ask("GET", rows, tokens[second])[0] == 200
            passed("turning a program off in Identity stops its next request, and nobody else's")
        print("WHOLE PATH PASSED", flush=True)
    finally:
        subprocess.run(["docker", "compose", "-p", API, "down", "--timeout", "10"], capture_output=True)
        subprocess.run(["docker", "rm", "--force", container], capture_output=True)
        subprocess.run(["docker", "image", "rm", API + ":test"], capture_output=True)
        r.WebServer.remove()
        if identity.HOME.exists():
            r.tool("remove", "--confirm", r.HOST)
        for name in (identity.NETWORK, identity.INSIDE, identity.SERVICES):
            subprocess.run(["docker", "network", "rm", name], capture_output=True)
        shutil.rmtree(work, ignore_errors=True)


if __name__ == "__main__":
    main()
