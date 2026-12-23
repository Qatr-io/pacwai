#!/usr/bin/env python3
"""Check the migration startup contract in rendered Helm manifests.

Usage: python3 migration_startup.py RENDERED_YAML

Only the Python standard library is used, like selector_isolation.py. The
assertions are scoped to the pacwai container and its ConfigMap so a probe on
the bundled postgres container cannot satisfy them accidentally.
"""

import re
import sys
from pathlib import Path


def indentation(line: str) -> int:
    return len(line) - len(line.lstrip(" \t"))


def nested_block(lines: list[str], index: int) -> list[str]:
    """Return the lines nested below lines[index], stopping at its sibling."""
    base = indentation(lines[index])
    block = []
    for line in lines[index + 1 :]:
        if not line.strip():
            continue
        if indentation(line) <= base:
            break
        block.append(line)
    return block


def key_block(lines: list[str], key: str) -> list[str] | None:
    for index, line in enumerate(lines):
        if line.strip() == f"{key}:":
            return nested_block(lines, index)
    return None


def scalar(lines: list[str], key: str) -> str | None:
    pattern = re.compile(rf"^\s*{re.escape(key)}:\s*(.*?)\s*$")
    for line in lines:
        match = pattern.match(line)
        if match:
            return match.group(1).strip().strip("\"'")
    return None


def pacwai_container(document: list[str]) -> list[str] | None:
    for index, line in enumerate(document):
        if line.strip() != "containers:":
            continue
        items = nested_block(document, index)
        for position, item in enumerate(items):
            match = re.match(r"^(\s*)- name:\s*[\"']?pacwai[\"']?\s*$", item)
            if match is None:
                continue
            base = len(match.group(1))
            block = [item]
            for nested in items[position + 1 :]:
                if nested.strip() and indentation(nested) <= base:
                    break
                block.append(nested)
            return block
    return None


def kind(document: list[str]) -> str | None:
    return scalar(document, "kind")


def main() -> None:
    if len(sys.argv) != 2:
        raise SystemExit("usage: migration_startup.py RENDERED_YAML")
    rendered = Path(sys.argv[1]).read_text()
    documents = [
        document.splitlines()
        for document in re.split(r"(?m)^---\s*$", rendered)
        if document.strip()
    ]
    failures: list[str] = []

    def check(condition: bool, message: str) -> None:
        if condition:
            print(f"ok  - {message}")
        else:
            failures.append(message)
            print(f"FAIL - {message}")

    server = None
    for document in documents:
        if kind(document) != "Deployment":
            continue
        container = pacwai_container(document)
        if container is not None:
            server = container
            break

    if server is None:
        check(False, "rendered output has a Deployment with a pacwai container")
    else:
        probe = key_block(server, "startupProbe")
        check(probe is not None, "pacwai container has a startupProbe")
        if probe is not None:
            check(scalar(probe, "periodSeconds") == "10", "startupProbe periodSeconds is 10")
            check(
                scalar(probe, "failureThreshold") == "30",
                "startupProbe failureThreshold is 30 (300 s budget)",
            )
            http_get = key_block(probe, "httpGet")
            check(http_get is not None, "startupProbe uses HTTP")
            if http_get is not None:
                check(scalar(http_get, "path") == "/api/v1/healthz", "startupProbe checks /api/v1/healthz")
                check(scalar(http_get, "port") == "http", "startupProbe uses the http port")

    configmap = None
    for document in documents:
        if kind(document) != "ConfigMap":
            continue
        data = key_block(document, "data")
        if data is not None and scalar(data, "PACWAI_HTTP_ADDR") is not None:
            configmap = data
            break

    check(configmap is not None, "rendered output has the pacwai ConfigMap")
    if configmap is not None:
        check(
            scalar(configmap, "PACWAI_MIGRATION_LOCK_TIMEOUT") == "240s",
            "PACWAI_MIGRATION_LOCK_TIMEOUT defaults to 240s",
        )

    if failures:
        raise SystemExit(f"{len(failures)} migration startup check(s) failed")
    print("all migration startup checks passed")


if __name__ == "__main__":
    main()
