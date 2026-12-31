#!/usr/bin/env python3
"""Run a Nudgebee install from your own container registry.

  overlay  print a Helm values overlay that moves every image to --registry
  list     print "<source> <target>" for every image to mirror, runtime ones too
  files    print "<source url> <target url>" for the forager installer files
           to host under --download-url
  check    render with the overlay and fail on any image left behind

The overlay also points the agent install commands the UI shows at your copies:
the forager image and chart and the K8s agent OCI chart on --registry, and the
forager installer files under --download-url.

Regenerate the overlay for each chart version. It pins that version's tags, so
reusing an old file on upgrade would hold scanners and shells at old images.

Needs helm, yq (mikefarah) and python 3.12 or newer.
"""
import argparse
import base64
import json
import re
import subprocess
import sys
import tarfile
import tempfile
import urllib.request
from pathlib import Path

GHCR = "ghcr.io/nudgebee"
REDHAT = "registry.access.redhat.com"
REPO_ROOT = Path(__file__).resolve().parent.parent
LOCAL_CHART = REPO_ROOT / "deploy/kubernetes/nudgebee"
CHECK_REGISTRY = "registry.example.com/mirror"
CHECK_PULL_SECRET = "mirror-pull"
PROFILER_VARIANTS = ("bpf", "jvm", "perf", "python", "ruby")
MOVER_IMAGE = f"{REDHAT}/ubi9/ubi-minimal:9.8-1794186349"
# forager is installed from the UI, not by this chart, so its version is the
# latest forager release rather than anything the chart pins.
FORAGER_IMAGE = f"{GHCR}/forager"
FORAGER_CHART = f"{GHCR}/charts/forager"
FORAGER_RELEASES = "https://github.com/nudgebee/forager/releases"
FORAGER_LATEST_API = "https://api.github.com/repos/nudgebee/forager/releases/latest"
FORAGER_FILES = [
    "install.sh",
    "install-macos.sh",
    "install.ps1",
    *(f"nudgebee-forager-{target}" for target in ("linux-amd64", "linux-arm64", "darwin-amd64", "darwin-arm64", "windows-amd64.exe")),
]
CHECK_FORAGER_VERSION = "0.0.0-check"
# The K8s agent chart the UI install commands pull, as an OCI artifact. Like
# forager, its version is the latest agent release, not what this chart bundles.
AGENT_CHART = f"{GHCR}/charts/nudgebee-agent"
AGENT_LATEST_API = "https://api.github.com/repos/nudgebee/k8s-agent/releases/latest"

# Optional components are on so the overlay, list and gate all see their images.
ALL_ON = [
    "nudgebee-agent.opentelemetry-collector.enabled=true",
    "nudgebee-agent.opencost.enabled=true",
    "nudgebee-agent.nodeAgent.enabled=true",
    "temporal.web.enabled=true",
    "llm-gateway.initCheckEnabled=true",
]
# Values the chart refuses to render without. They never reach the output.
RENDER_REQUIRED = [
    "nudgebee_secret.NUDGEBEE_LICENSE=render",
    "nudgebee_secret.NUDGEBEE_ENCRYPTION_KEY=" + "0" * 64,
    "agent.accessKey=render",
    "agent.accessSecret=render",
] + [
    f"nudgebee_secret.{k}=render"
    for k in (
        "NEXTAUTH_SECRET", "ACTION_API_SERVER_TOKEN", "WORKFLOW_SERVER_TOKEN",
        "LLM_SERVER_TOKEN", "LLM_SERVER_JWT_SECRET", "RAG_SERVER_TOKEN",
        "NOTIFICATION_SERVER_TOKEN", "ETL_SERVER_TOKEN", "GATEWAY_ACTION_TOKEN", "RELAY_SERVER_SECRET_KEY",
        "CLOUD_COLLECTOR_SERVER_TOKEN", "NEXTAUTH_DUMMY_CREDS_PASSWORD",
    )
]
OFF_REGISTRY = re.compile(r"(ghcr\.io/nudgebee|registry\.nudgebee\.com|docker\.io|mcr\.microsoft\.com|quay\.io)/\S+")
GO_DEFAULT = re.compile(r'viper\.SetDefault\("(\w*image)",\s*"([^"]+)"\)', re.IGNORECASE)
SCANNER_DEFAULT = re.compile(r'default(\w+)Image\s*=\s*"([^"]+)"')
# Config file -> the chart block whose env that service reads.
GO_DEFAULT_FILES = {
    "api-server/services/config/config.go": "services-server",
    "llm/llm-server/config/config.go": "llm-server",
    "runbook-server/config/config.go": "workflow-server",
}
SCANNER_DEFAULT_FILE = "api-server/services/scan_orchestrator/images.go"
# Agent workloads whose chart sets no pull secret yet. That fix belongs in the
# k8s-agent chart; drop each entry once the bundled agent version carries it.
KNOWN_NO_PULL_SECRET = {"StatefulSet nudgebee-clickhouse-shard0", "Job nudgebee-ch-schema-upgrade"}
SCANNER_ENV = {"Trivy": "TRIVY_IMAGE", "Popeye": "POPEYE_IMAGE", "KubeBench": "KUBE_BENCH_IMAGE", "Nova": "NOVA_IMAGE"}
# OCI refs pulled at runtime whose env key does not end in _IMAGE.
RUNTIME_REF_KEYS = {"TRIVY_DB_REPOSITORY"}
TRIVY_DB_DEFAULT = re.compile(r'defaultTrivyDBRepository\s*=\s*"([^"]+)"')


def run(*cmd):
    done = subprocess.run(cmd, capture_output=True, text=True)
    if done.returncode != 0:
        sys.exit(f"{' '.join(cmd[:3])} failed:\n{done.stderr}")
    return done.stdout


def load_yaml(path):
    return json.loads(run("yq", "-o=json", ".", str(path))) or {}


def unpack(chart, version, workdir):
    """Return the directory of an unpacked chart, from a local path or a remote ref."""
    workdir = Path(workdir)
    if Path(chart).is_dir():
        run("helm", "package", str(chart), "-d", str(workdir))
    else:
        pull = ["helm", "pull", chart, "-d", str(workdir)]
        run(*(pull + (["--version", version] if version else [])))
    archive = next(workdir.glob("*.tgz"))
    with tarfile.open(archive) as tar:
        tar.extractall(workdir / "chart", filter="data")
    return next((workdir / "chart").iterdir())


def subchart_values(chart_dir):
    """Yield (name, values) for each bundled subchart, packed or not."""
    charts = chart_dir / "charts"
    if not charts.is_dir():
        return
    for entry in sorted(charts.iterdir()):
        if entry.is_dir():
            if (entry / "values.yaml").is_file():
                yield entry.name, load_yaml(entry / "values.yaml")
        elif entry.suffix == ".tgz":
            with tarfile.open(entry) as tar, tempfile.TemporaryDirectory() as tmp:
                member = next((m for m in tar.getmembers() if m.name.count("/") == 1 and m.name.endswith("/values.yaml")), None)
                if member:
                    tar.extract(member, tmp, filter="data")
                    yield member.name.split("/")[0], load_yaml(Path(tmp) / member.name)


def merged(base, override):
    out = dict(base)
    for key, value in override.items():
        out[key] = merged(out[key], value) if isinstance(value, dict) and isinstance(out.get(key), dict) else value
    return out


def retarget(ref, registry):
    """Move one ref to the registry. Images from elsewhere keep only their last path part."""
    if ref == GHCR or ref.startswith(GHCR + "/"):
        return registry + ref[len(GHCR) :]
    return f"{registry}/{ref.rsplit('/', 1)[-1]}"


def collect(node, registry):
    """Return an overlay holding only the leaves of node that point at an image."""
    overlay = {}
    if node.get("registry") == "ghcr.io" and str(node.get("repository", "")).startswith("nudgebee/"):
        overlay["registry"] = registry
        overlay["repository"] = node["repository"].removeprefix("nudgebee/")
    elif node.get("registry") == REDHAT and node.get("repository"):
        # Same shape as retarget(): a mirror keeps only the last path part.
        overlay["registry"] = registry
        overlay["repository"] = str(node["repository"]).rsplit("/", 1)[-1]
    for key, value in node.items():
        if isinstance(value, dict):
            child = collect(value, registry)
            if child:
                overlay[key] = child
        elif isinstance(value, str) and value:
            # Red Hat images some charts give as a plain string (e.g. the agent's clickhouseWaitImage, tests.image).
            if (
                value == GHCR
                or value.startswith((GHCR + "/", REDHAT + "/"))
                or key.endswith("_IMAGE")
                or key in RUNTIME_REF_KEYS
            ):
                overlay[key] = retarget(value, registry)
    return overlay


def latest_release(api):
    request = urllib.request.Request(api, headers={"User-Agent": "registry-overlay", "Accept": "application/vnd.github+json"})
    with urllib.request.urlopen(request, timeout=30) as response:
        return json.load(response)["tag_name"]


def latest_forager_version():
    return latest_release(FORAGER_LATEST_API).removeprefix("v")


def latest_agent_chart_version():
    # Release tags are "nudgebee-agent-<chart version>".
    return latest_release(AGENT_LATEST_API).removeprefix("nudgebee-agent-")


def install_sources(registry, forager_version, download_url):
    """App env read by /api/public/app_config for the install commands the UI shows."""
    env = {
        "FORAGER_IMAGE": f"{retarget(FORAGER_IMAGE, registry)}:{forager_version}",
        "FORAGER_CHART": f"oci://{retarget(FORAGER_CHART, registry)}",
        "AGENT_CHART": f"oci://{retarget(AGENT_CHART, registry)}",
    }
    if download_url:
        env["FORAGER_DOWNLOAD_URL"] = download_url
    return env


def service_env(umbrella, block):
    return (umbrella.get(block) or {}).get("env") or {}


def require_runtime_values(umbrella):
    """Older charts keep runtime images in Go, so an overlay would miss them with no error."""
    if not service_env(umbrella, "workflow-server").get("SCRIPT_EXECUTOR_NODE_IMAGE"):
        sys.exit("this chart version has no runtime image values; use a newer chart")


def build_overlay(chart_dir, registry, pull_secret, sources):
    umbrella = load_yaml(chart_dir / "values.yaml")
    require_runtime_values(umbrella)
    overlay = collect(umbrella, registry)
    runner_env = []
    node_access = None
    for name, values in subchart_values(chart_dir):
        # A subchart reads its global block from ours (agent: global.clickhouseWaitImage).
        sub_global = collect(merged(values.pop("global", None) or {}, umbrella.get("global") or {}), registry)
        if sub_global:
            overlay["global"] = merged(overlay.get("global", {}), sub_global)
        effective = merged(values, umbrella.get(name) or {})
        child = collect(effective, registry)
        if child:
            overlay[name] = merged(overlay.get(name, {}), child)
        if name == "nudgebee-agent":
            runner_env = (effective.get("runner") or {}).get("additional_env_vars") or []
            node_access = (effective.get("runner") or {}).get("scannerNodeAccessImages")

    # The runner reads MOVER_IMAGE for PVC moves, and the agent chart has no value
    # for it. Helm replaces lists, so the chart's own entries are carried over.
    if not isinstance(runner_env, list) or not all(isinstance(env, dict) and "name" in env for env in runner_env):
        sys.exit("nudgebee-agent.runner.additional_env_vars must be a list of {name, value} entries")
    runner_env = [env for env in runner_env if env.get("name") != "MOVER_IMAGE"]
    runner_env.append({"name": "MOVER_IMAGE", "value": retarget(MOVER_IMAGE, registry)})
    overlay.setdefault("nudgebee-agent", {}).setdefault("runner", {})["additional_env_vars"] = runner_env
    # The agent runs a node-access scan (kube-bench) only from these repositories, and the
    # benchmark image is mirrored with the rest, so the list moves to the registry too.
    if isinstance(node_access, list) and node_access:
        overlay["nudgebee-agent"]["runner"]["scannerNodeAccessImages"] = [retarget(ref, registry) for ref in node_access]

    # The Temporal subchart takes its init containers as a list, so they are carried over too.
    for component in ("server", "admintools"):
        init_containers = ((umbrella.get("temporal") or {}).get(component) or {}).get("additionalInitContainers") or []
        if init_containers:
            overlay.setdefault("temporal", {}).setdefault(component, {})["additionalInitContainers"] = [
                {**container, "image": retarget(container["image"], registry)} for container in init_containers
            ]

    overlay.setdefault("app", {})["extraEnvVarsCM"] = sources

    # Explicit, so a values file that keeps init images elsewhere cannot win.
    overlay.setdefault("global", {}).setdefault("initImages", {})["registry"] = registry
    agent = overlay.setdefault("nudgebee-agent", {})
    if pull_secret:
        secrets = [{"name": pull_secret}]
        overlay.setdefault("global", {})["imagePullSecrets"] = secrets
        overlay.setdefault("nudgebee-qdrant-server", {})["imagePullSecrets"] = secrets
        overlay.setdefault("temporal", {})["imagePullSecrets"] = secrets
        agent.setdefault("runner", {})["imagePullSecrets"] = secrets
        agent.setdefault("kubewatch", {})["imagePullSecrets"] = secrets
        agent.setdefault("nodeAgent", {})["imagePullSecrets"] = secrets
        agent.setdefault("runnerServiceAccount", {})["imagePullSecrets"] = secrets
        agent.setdefault("opentelemetry-collector", {})["imagePullSecrets"] = secrets
        agent.setdefault("opencost", {})["imagePullSecrets"] = secrets
        agent.setdefault("clickhouse", {}).setdefault("image", {})["pullSecrets"] = secrets
        overlay.setdefault("llm-server", {}).setdefault("env", {})["LLM_SERVER_AGENT_CODEAGENT_IMAGE_PULL_SECRET"] = pull_secret
        overlay.setdefault("workflow-server", {}).setdefault("env", {})["SCRIPT_EXECUTOR_IMAGE_PULL_SECRET"] = pull_secret
    return overlay


def render(chart_dir, *values_files):
    cmd = ["helm", "template", "nudgebee", str(chart_dir)]
    for path in values_files:
        cmd += ["-f", str(path)]
    for item in ALL_ON + RENDER_REQUIRED:
        cmd += ["--set", item]
    return run(*cmd)


def rendered_images(manifest):
    found = re.findall(r"^\s*-?\s*image:\s*[\"']?([^\s\"']+)", manifest, re.MULTILINE)
    return sorted(set(found))


def runtime_images(values, found=None):
    """Images launched at runtime: they appear only as *_IMAGE (or RUNTIME_REF_KEYS) env values."""
    found = set() if found is None else found
    for key, value in values.items():
        if isinstance(value, dict):
            runtime_images(value, found)
        elif isinstance(value, str) and value and (key.endswith("_IMAGE") or key in RUNTIME_REF_KEYS):
            found.add(value)
    return found


def image_list(chart_dir, registry, forager_version, agent_chart_version):
    umbrella = load_yaml(chart_dir / "values.yaml")
    require_runtime_values(umbrella)
    sources = set(rendered_images(render(chart_dir))) | runtime_images(umbrella)
    profiler = ""
    for name, values in subchart_values(chart_dir):
        if name == "nudgebee-agent":
            effective = merged(values, umbrella.get(name) or {})
            profiler = (effective.get("runner") or {}).get("profilerImage", "")
    sources |= {profiler.replace("{}", variant) for variant in PROFILER_VARIANTS if profiler}
    sources.add(MOVER_IMAGE)
    # The forager and agent charts are OCI artifacts, so they are copied the same way.
    sources |= {f"{FORAGER_IMAGE}:{forager_version}", f"{FORAGER_CHART}:{forager_version}", f"{AGENT_CHART}:{agent_chart_version}"}
    return [(source, retarget(source, registry)) for source in sorted(sources)]


def forager_files(forager_version, download_url):
    """install.sh fetches <NB_DOWNLOAD_URL>/latest/download/<file>, the GitHub releases layout."""
    return [(f"{FORAGER_RELEASES}/download/v{forager_version}/{name}", f"{download_url}/latest/download/{name}") for name in FORAGER_FILES]


def check_go_defaults(umbrella):
    """Every image default in Go must match the chart, so a new one cannot bypass the overlay."""
    defaults = []
    for rel, block in GO_DEFAULT_FILES.items():
        for key, ref in GO_DEFAULT.findall((REPO_ROOT / rel).read_text()):
            defaults.append((rel, block, key.upper(), ref))
    for name, ref in SCANNER_DEFAULT.findall((REPO_ROOT / SCANNER_DEFAULT_FILE).read_text()):
        defaults.append((SCANNER_DEFAULT_FILE, "services-server", SCANNER_ENV[name], ref))
    for ref in TRIVY_DB_DEFAULT.findall((REPO_ROOT / SCANNER_DEFAULT_FILE).read_text()):
        defaults.append((SCANNER_DEFAULT_FILE, "services-server", "TRIVY_DB_REPOSITORY", ref))
    problems = []
    for rel, block, key, ref in defaults:
        actual = service_env(umbrella, block).get(key)
        if actual != ref:
            problems.append(f"{rel}: {key} defaults to {ref}, {block} env has {actual or 'nothing'}")
    return problems


def secret_values(manifest):
    with tempfile.NamedTemporaryFile("w", suffix=".yaml") as rendered:
        rendered.write(manifest)
        rendered.flush()
        secrets = json.loads(run("yq", "ea", "-o=json", '[select(.kind == "Secret")]', rendered.name))
    values = []
    for secret in secrets:
        values += [value for value in (secret.get("stringData") or {}).values() if isinstance(value, str)]
        for value in (secret.get("data") or {}).values():
            try:
                values.append(base64.b64decode(value).decode())
            except ValueError:
                continue
    return values


def check(chart_dir, overlay_path):
    problems = check_go_defaults(load_yaml(LOCAL_CHART / "values.yaml"))
    known = []
    manifest = render(chart_dir, overlay_path)
    images = rendered_images(manifest)
    problems += [f"image off registry: {image}" for image in images if not image.startswith(CHECK_REGISTRY + "/")]
    env_refs = re.findall(r"^\s*value:\s*[\"']?(\S+?)[\"']?\s*$", manifest, re.MULTILINE)
    problems += [f"env off registry: {ref}" for ref in env_refs if OFF_REGISTRY.fullmatch(ref)]
    for value in secret_values(manifest):
        problems += [f"secret off registry: {found.group()}" for found in OFF_REGISTRY.finditer(value)]
    for env, ref in (("FORAGER_IMAGE", FORAGER_IMAGE), ("FORAGER_CHART", FORAGER_CHART), ("AGENT_CHART", AGENT_CHART)):
        target = re.escape(retarget(ref, CHECK_REGISTRY).removeprefix("oci://"))
        if not re.search(rf"^\s*{env}: \"?(oci://)?{target}", manifest, re.MULTILINE):
            problems.append(f"{env} is not on the registry")
    for env in ("MOVER_IMAGE", "PROFILER_IMAGE"):
        if not re.search(rf"name: {env}\n\s*value: \"?{re.escape(CHECK_REGISTRY)}/", manifest):
            problems.append(f"{env} is not on the registry")
    for workload in re.split(r"^---$", manifest, flags=re.MULTILINE):
        kind = re.search(r"^kind: (Deployment|StatefulSet|DaemonSet|Job|CronJob)$", workload, re.MULTILINE)
        if kind and not re.search(rf"imagePullSecrets:\s*\n\s*- name: \"?{CHECK_PULL_SECRET}\"?\s*$", workload, re.MULTILINE):
            name = re.search(r"^  name: \"?([^\s\"]+)", workload, re.MULTILINE)
            workload_id = f"{kind.group(1)} {name.group(1) if name else '?'}"
            if workload_id in KNOWN_NO_PULL_SECRET:
                known.append(workload_id)
            else:
                problems.append(f"no pull secret: {workload_id}")
    if problems:
        sys.exit("registry overlay check failed:\n  " + "\n  ".join(problems))
    print(f"registry overlay check passed: {len(images)} images")
    for workload_id in known:
        print(f"  known gap, no pull secret: {workload_id}")


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("command", choices=("overlay", "list", "files", "check"))
    parser.add_argument("--registry", help="for example registry.example.com/nudgebee")
    parser.add_argument("--pull-secret", help="name of an existing pull secret in the release namespace")
    parser.add_argument("--chart", default=str(LOCAL_CHART), help="chart path or oci:// ref")
    parser.add_argument("--version", help="chart version, for an oci:// ref")
    parser.add_argument("--download-url", help="where you host the forager installer files, for example https://files.example.com/forager")
    parser.add_argument("--forager-version", help="forager release to mirror; defaults to the latest")
    parser.add_argument("--agent-chart-version", help="K8s agent chart version to mirror; defaults to the latest release")
    args = parser.parse_args()
    if args.command in ("overlay", "list") and not args.registry:
        parser.error("--registry is required")
    if args.command == "files" and not args.download_url:
        parser.error("--download-url is required")
    registry = (args.registry or CHECK_REGISTRY).rstrip("/")
    download_url = (args.download_url or "").rstrip("/")
    if args.command == "check":
        forager_version = CHECK_FORAGER_VERSION
    else:
        forager_version = (args.forager_version or latest_forager_version()).removeprefix("v")
        if not args.forager_version:
            # overlay pins this tag in FORAGER_IMAGE, so it must match what list mirrored.
            print(f"forager {forager_version}; pass --forager-version {forager_version} to overlay, list and files alike", file=sys.stderr)
    if args.command == "files":
        for source, target in forager_files(forager_version, download_url):
            print(source, target)
        return

    with tempfile.TemporaryDirectory() as workdir:
        chart_dir = unpack(args.chart, args.version, workdir)
        if args.command == "list":
            agent_chart_version = args.agent_chart_version or latest_agent_chart_version()
            for source, target in image_list(chart_dir, registry, forager_version, agent_chart_version):
                print(source, target)
            return
        pull_secret = CHECK_PULL_SECRET if args.command == "check" else args.pull_secret
        sources = install_sources(registry, forager_version, download_url)
        overlay = build_overlay(chart_dir, registry, pull_secret, sources)
        overlay_path = Path(workdir) / "overlay.json"
        overlay_path.write_text(json.dumps(overlay))
        if args.command == "check":
            check(chart_dir, overlay_path)
        else:
            print(run("yq", "-p=json", "-o=yaml", "-P", ".", str(overlay_path)), end="")


if __name__ == "__main__":
    main()
