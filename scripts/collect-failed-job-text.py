#!/usr/bin/env python3
"""Turn `gh run view --log-failed` text into JSON keyed by job name.

Each input line is the job name, the step name, and the log line, separated
by tabs. Stdout is a JSON object. Each value keeps the latest lines so a long
build log cannot push the error off the end.

Usage: scripts/collect-failed-job-text.py LOGFILE
"""

import json
import sys

KEEP = 3000


def main() -> None:
    if len(sys.argv) != 2:
        sys.exit("usage: scripts/collect-failed-job-text.py LOGFILE")
    jobs: dict[str, list[str]] = {}
    with open(sys.argv[1], encoding="utf-8", errors="replace") as handle:
        for raw in handle:
            parts = raw.rstrip("\n").split("\t", 2)
            if len(parts) < 3 or parts[0] == "":
                continue
            bucket = jobs.setdefault(parts[0], [])
            bucket.append(parts[2])
            if len(bucket) > KEEP:
                del bucket[: len(bucket) - KEEP]
    json.dump(
        {name: "\n".join(lines) for name, lines in jobs.items()},
        sys.stdout,
    )
    sys.stdout.write("\n")


if __name__ == "__main__":
    main()
