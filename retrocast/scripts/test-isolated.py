"""Run live Go tests on a new pair of disposable services, never an existing database."""

import argparse
import os
from pathlib import Path
import re
import secrets
import subprocess
import sys

ROOT = Path(__file__).resolve().parents[1]
FILE = ROOT / "compose.test.yml"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--race", action="store_true", help="enable the Go race detector")
    parser.add_argument("--repeat", type=int, default=1, help="run the suite again against the same test services")
    parser.add_argument("--redis-db", type=int, choices=range(16), default=7)
    args = parser.parse_args()
    if args.repeat < 1:
        parser.error("--repeat must be positive")

    project = "retrocast-test-" + secrets.token_hex(8)
    password = secrets.token_hex(24)
    # Leave external stack tests disabled even in a shell configured for them.
    env = {key: value for key, value in os.environ.items()
           if not key.upper().startswith(("COMPOSE_", "MINIO_"))
           and not key.upper().endswith("_STACK_TEST")}
    env.update(COMPOSE_DISABLE_ENV_FILE="1", TRIAL_PASSWORD=password)

    def compose(*options, capture=False):
        return subprocess.run(
            ["docker", "compose", "-p", project, "-f", str(FILE), *options],
            cwd=ROOT, env=env, check=True, text=True,
            stdout=subprocess.PIPE if capture else None,
        ).stdout

    def port(service, number):
        address = compose("port", service, str(number), capture=True).strip()
        if not re.fullmatch(r"127\.0\.0\.1:\d+", address):
            raise ValueError("Expected a single test port bound to loopback")
        return address

    def go(*args):
        # Do not include a generated database URL in failure messages.
        result = subprocess.run(["go", *args], cwd=ROOT, env=env)
        if result.returncode:
            sys.exit(result.returncode)

    module = (ROOT / "go.mod").read_text(encoding="utf-8")
    migrate = re.search(r"github\.com/golang-migrate/migrate/v4 (v\d+\.\d+\.\d+)\b", module)
    if not migrate:
        sys.exit("Missing migration tool version in go.mod")
    print(f"Using disposable services in {project}", flush=True)
    try:
        compose("up", "--detach", "--wait", "--wait-timeout", "60")
        db = port("postgres", 5432)
        cache = port("redis", 6379)
        dsn = f"postgres://fixture:{password}@{db}/fixture?sslmode=disable"
        env.update(DATABASE_URL=dsn, RETROCAST_MEMBER_TEST_DSN=dsn,
                   REDIS_URL=f"redis://:{password}@{cache}/{args.redis_db}")
        go("run", "-tags", "postgres", "github.com/golang-migrate/migrate/v4/cmd/migrate@" + migrate[1],
           "-path=migrations", "-database", dsn, "up")
        for run in range(args.repeat):
            print(f"Suite {run + 1} of {args.repeat}, Redis DB {args.redis_db}", flush=True)
            go("test", "-count=1", *(["-race"] if args.race else []), "./...")
    finally:
        compose("down", "--volumes", "--timeout", "5")


if __name__ == "__main__":
    main()
