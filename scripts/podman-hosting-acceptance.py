#!/usr/bin/env python3
"""Harmless rootful Linux/amd64 hosting acceptance; artifacts contain fixture secrets."""
import argparse
import hashlib
import json
import os
from pathlib import Path
import platform
import re
import secrets
import sqlite3
import socket
import traceback
import subprocess
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request

REPO = Path(__file__).resolve().parents[1]
PROJECT = "hosting-check"
SIGNUP = "hosting-signup"
BASE = "http://127.0.0.1:18081"
REGISTRY = "127.0.0.1:19100"
NAMES = ["hosting-brain", "hosting-registry-proxy", "hosting-registry"]
STATE = {}
ROOT = None


def check(condition, message):
    if not condition:
        raise RuntimeError(message)


def command(*args, stdin=None, env=None, allow_failure=False):
    result = subprocess.run(args, input=stdin, text=True, capture_output=True, env=env)
    if result.returncode and not allow_failure:
        # Keep upstream output private: it can include synthetic credentials/config.
        (ROOT / "command-failure.private.log").write_text(result.stderr + result.stdout)
        raise RuntimeError(f"{args[0]} {args[1]} failed; inspect private command-failure log")
    return result.stdout.strip()


def podman(*args, **kwargs):
    return command("podman", *args, **kwargs)


def api(method, path, body=None, headers=None, status=200, raw=False, timeout=90):
    credentials = {"X-API-Key": STATE["owner"]} if headers is None else headers.copy()
    if headers is None and method not in ("GET", "HEAD"):
        credentials["X-Ovek-Reauth-Token"] = STATE.get("reauth", "")
    req = urllib.request.Request(BASE + path, method=method,
        data=None if body is None else json.dumps(body).encode(),
        headers={"Content-Type": "application/json", **credentials})
    try:
        with urllib.request.urlopen(req, timeout=timeout) as response:
            code, payload = response.status, response.read()
    except urllib.error.HTTPError as error:
        code, payload = error.code, error.read()
    if code!=status:
        (ROOT / "api-failure.private.json").write_bytes(payload)
    check(code == status, f"{method} {path}: HTTP {code}, expected {status}")
    text = payload.decode()
    for secret in [STATE.get("registryPassword"), STATE.get("token"), STATE.get("owner")]:
        if secret:
            check(secret not in text, f"credential in response from {path}")
    return text if raw else (json.loads(text) if text else None)


def ready():
    for _ in range(80):
        try:
            api("GET", "/readyz", headers={}, timeout=2)
            return
        except (OSError, RuntimeError):
            time.sleep(.25)
    raise RuntimeError("isolated Brain did not become ready")


def save():
    (ROOT / "fixture-state.private.json").write_text(json.dumps(STATE, indent=2))


def reauth():
    STATE["reauth"] = api("POST", "/v1/auth/reauth", {"password": STATE["password"]})["reauthToken"]


def wait(path, outcome="succeeded"):
    for _ in range(240):
        result = api("GET", path)
        if result["status"] not in ("queued", "preparing", "running"):
            check(result["status"] == outcome, f"{path}: {result['status']}, expected {outcome}")
            return result
        time.sleep(.25)
    raise RuntimeError(f"{path} did not finish")


def deploy(image, project=PROJECT, outcome="succeeded"):
    job = api("POST", f"/v1/projects/{project}/runs", {"capsuleRef": image}, status=202)
    return wait("/v1/jobs/" + job["id"], outcome)


def runtime(project=PROJECT):
    return api("GET", f"/v1/projects/{project}/runtime")


def app_url(project=PROJECT):
    name = runtime(project)["app"]["containerName"]
    inspected = json.loads(podman("inspect", name))[0]
    ip = inspected["NetworkSettings"]["Networks"][project + "-net"]["IPAddress"]
    return f"http://{ip}:8080", inspected


def app_state(version, counter):
    url, inspected = app_url()
    with urllib.request.urlopen(url + "/health", timeout=10) as response:
        data = json.load(response)
    check((data["version"], data["uid"], data["gid"], data["counter"]) == (version, 65532, 65532, counter), "app content/UID/SQLite state mismatch")
    check(not any(e.startswith("POCKETBASE_URL=") for e in inspected["Config"]["Env"]), "none app received PocketBase env")
    check(not any("pb_data" in m["Source"] or "workflow-payloads" in m["Source"] for m in inspected["Mounts"]), "unexpected app bind")
    return url, data


def build_image(name, context, contents, binary):
    directory = ROOT / context
    directory.mkdir()
    (directory / "Containerfile").write_text(contents)
    (directory / "program").write_bytes(binary.read_bytes())
    (directory / "program").chmod(0o755)
    podman("build", "--no-cache", "-q", "-t", name, str(directory))


def verify_context_privacy():
    context=ROOT / "privacy-context"
    context.mkdir()
    (context / ".dockerignore").write_bytes((REPO / ".dockerignore").read_bytes())
    private=ROOT / "disposable-private-sentinel"
    private.mkdir()
    (private / "sentinel").write_text("disposable sentinel")
    (context / ".backlot").symlink_to(private,target_is_directory=True)
    for name in (".llms", ".git", ".sl"):
        (context / name).mkdir()
        (context / name / "sentinel").write_text("disposable sentinel")
    for name in (".env.fixture","state.db","state.db-wal","master.key","backup.tar.gz"):
        (context / name).write_text("disposable sentinel")
    (context / "allowed-source.txt").write_text("allowed source")
    (context / "Containerfile").write_text("FROM docker.io/library/debian:bookworm-slim\nCOPY . /context/\nRUN test -f /context/allowed-source.txt && test ! -e /context/.backlot && test ! -L /context/.backlot && test ! -e /context/.llms && test ! -e /context/.git && test ! -e /context/.sl && test ! -e /context/.env.fixture && test ! -e /context/state.db && test ! -e /context/state.db-wal && test ! -e /context/master.key && test ! -e /context/backup.tar.gz\n")
    podman("build","--no-cache","-q","-t","localhost/hosting-context-guard:acceptance",str(context))
    STATE["contextPrivacy"] = True


def start_services():
    for name in ["hosting-registry", "hosting-registry-proxy", "hosting-brain"]:
        podman("start", name)
    ready()


def prepare():
    check(not (ROOT / "state").exists(), "prepare requires fresh state; use a new artifact directory")
    for name in NAMES:
        check(not podman("ps", "-a", "--filter", "name=^" + name + "$", "--format", "{{.Names}}"), "fixture container already exists")
    for project in (PROJECT, SIGNUP):
        check(not podman("ps", "-a", "--filter", "label=ovek.project=" + project, "--format", "{{.Names}}"), "fixture project already has containers")
        check(not podman("network", "ls", "--filter", "name=^" + project + "-net$", "--format", "{{.Name}}"), "fixture project network exists")
    check(not podman("network", "ls", "--filter", "name=^hosting-registry-net$", "--format", "{{.Name}}"), "fixture registry network exists")
    for port in (18081, 19100):
        with socket.socket() as probe:
            probe.bind(("127.0.0.1", port))
    check(not podman("ps","-aq","--filter","label=ovek.role=workflow"),"another workflow container exists; use an idle disposable engine")
    STATE["ownsFixture"] = True
    STATE.update(password=secrets.token_urlsafe(24), registryPassword=secrets.token_urlsafe(24))
    save()
    for directory in ("state", "projects"):
        (ROOT / directory).mkdir(mode=0o755)
    binary_dir = os.environ.get("OVEK_HOSTING_BIN_DIR")
    if binary_dir:
        bins = Path(binary_dir).resolve()
    else:
        bins = ROOT / "bin"
        bins.mkdir()
        for name, package in [("brain", "./cmd/brain"), ("fixture", "./internal/acceptance/hosting-fixture"), ("ovek", "./cmd/ovek")]:
            command("go", "build", "-o", str(bins / name), package, env={**os.environ, "CGO_ENABLED": "0"})
    STATE["bins"] = str(bins)
    for name in ("brain", "fixture", "ovek"):
        check((bins / name).is_file(), f"missing {name} binary")
    # Every required public package is pulled, even if cached. A failed pull is fatal.
    (ROOT / "anonymous-auth.private.json").write_text(json.dumps({"auths":{}}))
    for image in ("docker.io/library/debian:bookworm-slim", "docker.io/library/registry:2", "ghcr.io/massivemoose/ovek-pocketbase:v0.38.1", "ghcr.io/massivemoose/ovek-signup-example:latest"):
        podman("pull", "--authfile", str(ROOT / "anonymous-auth.private.json"), image)
    verify_context_privacy()
    if not podman("network", "ls", "--filter", "name=^ovek-net$", "--format", "{{.Name}}"):
        podman("network", "create", "ovek-net")
        STATE["createdEdge"] = True
        save()
    podman("network", "create", "hosting-registry-net")
    (ROOT / "registry-credentials.private.json").write_text(json.dumps({"Username": "fixture", "Password": STATE["registryPassword"]}))
    for version in ("v1", "v2", "broken"):
        contents = f'FROM docker.io/library/debian:bookworm-slim\nCOPY program /fixture\nUSER 65532:65532\nENV PORT=8080 FIXTURE_VERSION={version}\nENTRYPOINT ["/fixture"]\n'
        if version == "broken":
            contents += 'CMD ["unknown"]\n'
        build_image("localhost/hosting:" + version, "build-" + version, contents, bins / "fixture")
    build_image("localhost/hosting-brain:acceptance", "build-brain", 'FROM docker.io/library/debian:bookworm-slim\nCOPY program /usr/local/bin/brain\nENTRYPOINT ["/usr/local/bin/brain"]\n', bins / "brain")
    podman("run", "-d", "--name", "hosting-registry", "--network", "hosting-registry-net", "docker.io/library/registry:2")
    podman("run", "-d", "--name", "hosting-registry-proxy", "--network", "hosting-registry-net", "--user", "0", "-p", "127.0.0.1:19100:8080", "-v", str(ROOT / "registry-credentials.private.json") + ":/fixture-credentials.json:ro,Z", "localhost/hosting:v1", "registry-proxy")
    for _ in range(80):
        try:
            urllib.request.urlopen("http://" + REGISTRY + "/v2/", timeout=2)
        except urllib.error.HTTPError as error:
            if error.code == 401:
                break
        except OSError:
            pass
        time.sleep(.25)
    podman("login", "--tls-verify=false", "--authfile", str(ROOT / "push-auth.private.json"), "--username", "fixture", "--password-stdin", REGISTRY, stdin=STATE["registryPassword"])
    for version in ("v1", "v2", "broken"):
        podman("push", "--tls-verify=false", "--authfile", str(ROOT / "push-auth.private.json"), "localhost/hosting:" + version, REGISTRY + "/hosting:" + version)
    podman("run", "-d", "--name", "hosting-brain", "--hostname", "hosting-brain", "--network", "ovek-net", "--security-opt", "label=disable", "-p", "127.0.0.1:18081:8081", "-v", "/run/podman/podman.sock:/run/podman/podman.sock", "-v", str(ROOT / "state") + ":/var/lib/ovek", "-v", str(ROOT / "projects") + ":" + str(ROOT / "projects"), "-e", "OVEK_AUTH_MODE=prod", "-e", "REGISTRY_INSECURE=true", "-e", "PROJECTS_HOST_DATA_DIR=" + str(ROOT / "projects"), "-e", "OVEK_HOST_DATA_DIR=" + str(ROOT / "state"), "-e", "OVEK_APP_BRAIN_URL=http://hosting-brain:8081", "localhost/hosting-brain:acceptance")
    ready()
    STATE["owner"] = api("POST", "/v1/auth/bootstrap", {"username": "fixture", "password": STATE["password"]}, headers={}, status=201)["apiKey"]
    reauth()
    path = "/v1/projects/" + PROJECT
    config = ROOT / "cli" / "ovek"
    config.mkdir(parents=True)
    (config / "config.json").write_text(json.dumps({"activeProfile": "default", "profiles": {"default": {"host": BASE, "apiKey": STATE["owner"]}}}))
    env = {**os.environ, "XDG_CONFIG_HOME": str(ROOT / "cli")}
    command(str(bins / "ovek"),"project","settings","set",PROJECT,"--database-mode","none","--create",stdin=STATE["password"]+"\n",env=env)
    api("PUT", "/v1/registry/credentials/" + REGISTRY, {"username": "fixture", "password": STATE["registryPassword"]})
    output=command(str(bins / "ovek"),"project","token","create",PROJECT,"--label","dashboard","--scopes","workflow:read,workflow:run:probe",stdin=STATE["password"]+"\n",env=env)
    token=re.search(r"^Token\s+(pat_[0-9a-f]{32}_[0-9a-f]{48})\s*$",output,re.MULTILINE)
    check(token is not None,"CLI did not return a one-time project token")
    STATE.update(token=token.group(1),tokenID=token.group(1).split("_")[1])
    output=command(str(bins / "ovek"),"secret","set",PROJECT,"DASHBOARD_TOKEN",stdin=STATE["token"]+"\n"+STATE["password"]+"\n",env=env)
    check(STATE["token"] not in output,"secret CLI exposed stored token")
    deploy(REGISTRY + "/hosting:v1")
    url, _ = app_state("v1", 1)
    api("PUT", path + "/env/FIXTURE_APP_URL", {"value": url, "secret": False})
    command(str(bins / "ovek"),"workflow","set",PROJECT,"probe","--image",REGISTRY+"/hosting:v1","--command","/fixture","--args-json",json.dumps(["probe","literal ; $(never-run)",""]),"--schedule","0 9 1 1 *","--timezone","America/New_York","--timeout","15s",stdin=STATE["password"]+"\n",env=env)
    definition=api("GET",path+"/workflows/probe")
    check(definition["scheduleTimezone"] == "America/New_York" and "T14:00:00Z" in definition["nextScheduledAt"], "named timezone/next fire mismatch")
    for _ in range(2):
        with urllib.request.urlopen(urllib.request.Request(url + "/trigger", method="POST", data=b""), timeout=20) as response:
            check(response.status == 202, "dashboard trigger failed")
            run = json.load(response)
        if "runID" in STATE:
            check(run["id"] == STATE["runID"], "dashboard retry inserted duplicate run")
        STATE["runID"] = run["id"]
    wait(path + "/workflow-runs/" + STATE["runID"])
    _, data = app_state("v1", 2)
    check(data["workflowFile"] == "workflow shared data", "app cannot read workflow file")
    logs = api("GET", path + "/workflow-runs/" + STATE["runID"] + "/logs", headers={"X-Ovek-Project-Token": STATE["token"]}, raw=True)
    check("SQLite and project network passed" in logs, "workflow contract proof missing")
    api("PUT", path + "/workflows/short", {"imageRef": REGISTRY + "/hosting:v1", "command": "/fixture", "args": ["sleep"], "timeout": "500ms", "enabled": False})
    short = api("POST", path + "/workflows/short/runs", {}, status=202)
    wait(path + "/workflow-runs/" + short["id"], "timed_out")
    check(not podman("ps", "-aq", "--filter", "label=ovek.project="+PROJECT, "--filter", "label=ovek.role=workflow"), "terminal workflow container remains")
    before = runtime()["app"]["containerName"]
    deploy(REGISTRY + "/hosting:broken", outcome="failed")
    check(runtime()["app"]["containerName"] == before, "failed deploy replaced healthy app")
    app_state("v1", 2)
    check(len(podman("ps", "-aq", "--filter", "label=ovek.project="+PROJECT,"--filter","label=ovek.role=app").splitlines())==1,"failed deployment left an extra app")
    api("DELETE", "/v1/registry/credentials/" + REGISTRY, status=204)
    error = api("PUT", path + "/workflows/missing-credentials", {"imageRef": REGISTRY + "/hosting:v1"}, status=502, raw=True)
    check("auth" in error.lower() or "denied" in error.lower(), "unhelpful private pull failure")
    deploy(REGISTRY + "/hosting:v2", outcome="failed")
    app_state("v1", 2)
    api("PUT", "/v1/registry/credentials/" + REGISTRY, {"username": "fixture", "password": STATE["registryPassword"]})
    deploy(REGISTRY + "/hosting:v2")
    app_state("v2", 2)
    for _ in range(40):
        if not podman("ps", "-a", "--filter", "name=^"+before+"$", "--format", "{{.Names}}"):
            break
        time.sleep(.25)
    else:
        raise RuntimeError("superseded app remains after promotion")
    # Required public signup regression includes a real record write, not just an open port.
    signup = "/v1/projects/" + SIGNUP
    api("PUT", signup + "/settings", {"databaseMode": "pocketbase", "create": True})
    api("POST", signup + "/pocketbase/init", {"appSecrets": True})
    deploy("ghcr.io/massivemoose/ovek-signup-example:latest", SIGNUP)
    signup_url, _ = app_url(SIGNUP)
    class NoRedirect(urllib.request.HTTPRedirectHandler):
        def redirect_request(self, req, fp, code, msg, headers, newurl):
            return None
    try:
        urllib.request.build_opener(NoRedirect).open(urllib.request.Request(signup_url + "/signup", data=urllib.parse.urlencode({"email": "hosting@example.invalid"}).encode()), timeout=15)
        raise RuntimeError("signup did not redirect")
    except urllib.error.HTTPError as response:
        check(response.code in (302, 303) and response.headers.get("Location") == "/success", "PocketBase signup write failed")
    api("DELETE", signup + "/runtime?removeDatabase=true", status=204)
    # Read the same accepted definitions and token metadata through the public CLI.
    output = command(str(bins / "ovek"), "workflow", "status", PROJECT, "probe", env=env)
    check("America/New_York" in output and "15s" in output, "CLI schedule/budget output missing")
    output = command(str(bins / "ovek"), "project", "token", "list", PROJECT, env=env)
    check("dashboard" in output and STATE["token"] not in output, "CLI token metadata contract failed")
    STATE["bootID"] = Path("/proc/sys/kernel/random/boot_id").read_text().strip()
    STATE["runs"] = [(r["id"], r["status"]) for r in api("GET", path + "/workflow-runs")]
    STATE["binarySHA256"] = hashlib.sha256((bins / "brain").read_bytes()).hexdigest()
    STATE["fixtureSHA256"] = hashlib.sha256((bins / "fixture").read_bytes()).hexdigest()
    STATE["cliSHA256"] = hashlib.sha256((bins / "ovek").read_bytes()).hexdigest()
    STATE["imageID"] = podman("image", "inspect", "localhost/hosting-brain:acceptance", "--format", "{{.Id}}")
    STATE["images"] = {image:podman("image","inspect",image,"--format","{{.Id}} {{json .RepoDigests}}") for image in (REGISTRY+"/hosting:v1",REGISTRY+"/hosting:v2","ghcr.io/massivemoose/ovek-pocketbase:v0.38.1","ghcr.io/massivemoose/ovek-signup-example:latest")}
    STATE["sourceRevision"] = os.environ.get("GITHUB_SHA", os.environ.get("OVEK_HOSTING_SOURCE_REVISION","uncommitted working copy"))
    save()
    podman("stop", "hosting-brain")
    print("PREPARED: shared data/UID/argv/private Brain/tokens/private pulls/failure/replacement/timeouts/PocketBase/CLI passed; reboot not yet accepted", flush=True)


def resume(require_reboot):
    STATE.update(json.loads((ROOT / "fixture-state.private.json").read_text()))
    boot = Path("/proc/sys/kernel/random/boot_id").read_text().strip()
    if require_reboot:
        check(boot != STATE["bootID"], "resume requires an actual host reboot; use restart for the explicitly narrower CI check")
    start_services()
    reauth()
    path = "/v1/projects/" + PROJECT
    app_state("v2", 2)
    runs = [(r["id"], r["status"]) for r in api("GET", path + "/workflow-runs")]
    check(runs == [tuple(r) for r in STATE["runs"]], "restart changed/replayed workflow history")
    definition = api("GET", path + "/workflows/probe", headers={"X-Ovek-Project-Token": STATE["token"]})
    check(definition["scheduleTimezone"] == "America/New_York", "timezone lost on restart")
    api("DELETE", path + "/tokens/" + STATE["tokenID"], status=204)
    api("GET", path + "/workflows", headers={"X-Ovek-Project-Token": STATE["token"]}, status=401)
    api("PUT", path + "/workflows/after-reboot", {"imageRef": REGISTRY+"/hosting:v2", "enabled":False})
    # Removal must retain shared data even when the app, database and network disappear.
    api("DELETE", path + "/runtime/app?removeDatabase=true", status=204)
    db = sqlite3.connect(ROOT / "projects" / PROJECT / "data" / "state.db")
    check(db.execute("SELECT counter FROM state").fetchone()[0] == 2, "app removal lost SQLite state")
    db.close()
    db = sqlite3.connect(ROOT / "state" / "brain.db")
    check(db.execute("PRAGMA integrity_check").fetchone()[0] == "ok" and not db.execute("PRAGMA foreign_key_check").fetchall(), "Brain DB integrity failed")
    db.close()
    signoff = {"result": "PASS", "hostReboot": require_reboot, "contextPrivacy":STATE["contextPrivacy"], "bootIDBefore": STATE["bootID"], "bootIDAfter": boot, "binarySHA256": STATE["binarySHA256"], "fixtureSHA256":STATE["fixtureSHA256"], "cliSHA256":STATE["cliSHA256"], "imageID": STATE["imageID"], "images":STATE["images"], "sourceRevision":STATE["sourceRevision"], "workflowHistoryUnchanged": True, "releaseArtifactQualified": False}
    cleanup()
    (ROOT / "signoff.json").write_text(json.dumps(signoff, indent=2) + "\n")
    print("PASS: combined hosting acceptance; host reboot " + ("VERIFIED" if require_reboot else "NOT RUN (restart-only CI proof)"), flush=True)


def cleanup():
    check(STATE.get("ownsFixture"),"artifact directory does not own fixture resources")
    for project in (PROJECT, SIGNUP):
        ids = podman("ps", "-aq", "--filter", "label=ovek.project=" + project).splitlines()
        if ids:
            podman("rm", "-f", *ids)
    for name in NAMES:
        podman("rm", "-f", "--ignore", name)
    for name in (PROJECT + "-net", SIGNUP + "-net", "hosting-registry-net"):
        if podman("network", "ls", "--filter", "name=^"+name+"$", "--format", "{{.Name}}"):
            podman("network", "rm", name)
    if STATE.get("createdEdge"):
        podman("network", "rm", "ovek-net")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("phase", choices=("prepare", "resume", "restart", "cleanup"))
    args = parser.parse_args()
    check(os.geteuid() == 0 and platform.system() == "Linux" and platform.machine() == "x86_64", "requires rootful Linux/amd64")
    os.umask(0o077)
    ROOT = Path(os.environ.get("OVEK_HOSTING_ACCEPTANCE_DIR") or tempfile.mkdtemp(prefix="ovek-hosting-")).resolve()
    ROOT.mkdir(parents=True, exist_ok=True)
    check(ROOT!=REPO and REPO not in ROOT.parents and ROOT not in REPO.parents,"artifact directory must be outside the source checkout and its parent directories")
    check(ROOT.stat().st_mode & 0o077 == 0,"artifact directory must be private (mode 0700)")
    print("Private acceptance artifacts: " + str(ROOT), flush=True)
    os.chdir(REPO)
    try:
        if args.phase in ("prepare", "restart"):
            prepare()
        if args.phase in ("resume", "restart"):
            resume(args.phase == "resume")
        if args.phase == "cleanup":
            STATE.update(json.loads((ROOT / "fixture-state.private.json").read_text()))
            cleanup()
    except Exception:
        (ROOT / "failure.private.log").write_text(traceback.format_exc())
        (ROOT / "signoff.json").write_text(json.dumps({"result":"FAIL","phase":args.phase})+"\n")
        if STATE.get("ownsFixture"):
            save()
            logs=subprocess.run(["podman","logs","hosting-brain"],capture_output=True,text=True)
            (ROOT / "brain.private.log").write_text(logs.stdout+logs.stderr)
            try:
                cleanup()
            except Exception:
                (ROOT / "cleanup-failure.private.log").write_text(traceback.format_exc())
        raise SystemExit("FAIL: inspect private acceptance artifacts; no passing signoff written")
