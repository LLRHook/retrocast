"""Check the deployed build inputs offline. Run from any working directory."""

from pathlib import Path
import re
import sys

ROOT = Path(__file__).resolve().parents[2]
API = ROOT / "retrocast"
CI = ROOT / ".github/workflows/ci.yml"
COMPOSE = API / "docker-compose.yml"
LOCAL = {"${COMPOSE_PROJECT_NAME:-retrocast}-api", "retrocast-minio:RELEASE.2025-10-15T17-29-55Z"}


def inputs(path):
    for number, line in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
        match = re.match(r"^\s*(?:FROM\s+|# syntax=|image:\s+)(\S+)", line)
        if match:
            image = match[1]
            if path == COMPOSE and image in LOCAL:
                continue
            yield number, "image", image
        action = re.match(r"^\s*(?:-\s+)?uses:\s+(\S+)", line)
        if action and not action[1].startswith("./"):
            yield number, "action", action[1]


def main():
    counts = {"action": 0, "image": 0}
    problems = []
    for path in [CI, COMPOSE, API / "compose.test.yml", API / "Dockerfile", API / "Dockerfile.minio", ROOT / "retrocast-web/Dockerfile"]:
        refs = list(inputs(path))
        if not refs:
            problems.append(f"{path.name} has no recognized build inputs")
        for line, kind, value in refs:
            counts[kind] += 1
            expected = r"[^@]+@[a-f0-9]{40}" if kind == "action" else r"[^@]+@sha256:[a-f0-9]{64}"
            if not re.fullmatch(expected, value):
                problems.append(f"{path.relative_to(ROOT)} line {line} needs a pinned {kind}")

    expected_images = {v for _, kind, v in inputs(CI) if kind == "image"}
    test_images = {v for _, kind, v in inputs(API / "compose.test.yml") if kind == "image"}
    if not test_images.issubset(expected_images):
        problems.append("Use the same PostgreSQL and Redis images for local and hosted tests")
    workflow = CI.read_text(encoding="utf-8")
    module = (API / "go.mod").read_text(encoding="utf-8")
    migrate = re.search(r"github\.com/golang-migrate/migrate/v4 (v\d+\.\d+\.\d+)\b", module)
    if not migrate or f"github.com/golang-migrate/migrate/v4/cmd/migrate@{migrate[1]} " not in workflow:
        problems.append("Use the same migrate version for CI and go.mod")
    go = re.search(r"FROM golang:(\d+\.\d+\.\d+)-", (API / "Dockerfile").read_text(encoding="utf-8"))
    if not go or f"go-version: '{go[1]}'" not in workflow:
        problems.append("Use the same Go toolchain for CI and the API image")
    if problems:
        sys.exit("\n".join(problems))
    print(f"Checked {counts['image']} image inputs and {counts['action']} action uses")


if __name__ == "__main__":
    main()
