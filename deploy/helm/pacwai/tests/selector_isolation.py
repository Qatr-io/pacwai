#!/usr/bin/env python3
"""Check Deployment and Service selector isolation in rendered Helm output.

The input is the output of `helm template pacwai deploy/helm/pacwai`. Only the
standard library is used so the chart CI job does not need a YAML package.
"""

import re
import sys
from pathlib import Path


def resource_selectors(rendered: str, kind: str) -> dict[str, dict[str, str]]:
    selectors = {}
    for document in re.split(r"(?m)^---\s*$", rendered):
        if not re.search(rf"(?m)^kind: {re.escape(kind)}\s*$", document):
            continue
        name = re.search(r"(?m)^  name: ([^\n]+)$", document)
        selector = re.search(
            r"(?ms)^  selector:\n(.*?)(?=^  [A-Za-z]|\Z)", document
        )
        if name is None or selector is None:
            raise ValueError(f"could not parse a {kind} selector")
        body = selector.group(1)
        if re.search(r"(?m)^[ \t]+matchExpressions[ \t]*:", body):
            raise ValueError(f"{kind} uses unsupported matchExpressions")
        labels = {}
        for match in re.finditer(
            r"(?m)^[ \t]+([A-Za-z0-9._/-]+):[ \t]+(.+)$", body
        ):
            key, value = match.groups()
            if key not in {"matchLabels", "matchExpressions"}:
                labels[key] = value.strip().strip("\"'")
        selectors[name.group(1).strip()] = labels
    return selectors


def check_pair(kind: str, server: dict[str, str], postgres: dict[str, str]) -> None:
    if server.get("app.kubernetes.io/component") != "server":
        raise SystemExit(f"server {kind} selector must include component=server")
    if postgres.get("app.kubernetes.io/component") != "postgres":
        raise SystemExit(f"Postgres {kind} selector must include component=postgres")

    # Exact-match selectors are disjoint only when at least one shared label
    # has different values. Otherwise a pod carrying their union matches both.
    if not any(
        key in postgres and value != postgres[key]
        for key, value in server.items()
    ):
        raise SystemExit(f"server and Postgres {kind} selectors overlap")


def main() -> None:
    if len(sys.argv) != 2:
        raise SystemExit("usage: selector_isolation.py RENDERED_YAML")
    rendered = Path(sys.argv[1]).read_text()
    deployments = resource_selectors(rendered, "Deployment")
    services = resource_selectors(rendered, "Service")
    try:
        server_deployment = deployments["pacwai"]
        postgres_deployment = deployments["pacwai-postgres"]
        server_service = services["pacwai"]
        postgres_service = services["pacwai-postgres"]
    except KeyError as error:
        raise SystemExit(f"missing expected resource: {error}") from error

    check_pair("Deployment", server_deployment, postgres_deployment)
    check_pair("Service", server_service, postgres_service)
    if server_deployment != server_service:
        raise SystemExit("server Deployment and Service selectors differ")
    if postgres_deployment != postgres_service:
        raise SystemExit("Postgres Deployment and Service selectors differ")
    print("Deployment and Service selectors are disjoint")


if __name__ == "__main__":
    main()
