#!/usr/bin/env python3
"""Fail if a selector in a rendered chart matches anything but one component.

Overlapping selectors are valid Kubernetes, so neither helm lint nor kubeconform
reports them.

Usage: helm template gw deploy/helm/llm-gateway | scripts/check-chart-selectors.py
"""
import sys

import yaml

docs = [doc for doc in yaml.safe_load_all(sys.stdin) if doc]
pods = {
    doc["metadata"]["name"]: doc["spec"]["template"]["metadata"]["labels"]
    for doc in docs
    if doc["kind"] == "Deployment"
}
services = {
    doc["metadata"]["name"]: doc["metadata"]["labels"]
    for doc in docs
    if doc["kind"] == "Service"
}

failed = checked = 0
for doc in docs:
    kind, name = doc["kind"], doc["metadata"]["name"]
    if kind == "Service":
        selector, targets = doc["spec"]["selector"], pods
    elif kind in ("Deployment", "PodDisruptionBudget"):
        selector, targets = doc["spec"]["selector"]["matchLabels"], pods
    elif kind == "ServiceMonitor":
        selector, targets = doc["spec"]["selector"]["matchLabels"], services
    else:
        continue
    matched = [target for target, labels in targets.items() if selector.items() <= labels.items()]
    ok = len(matched) == 1
    checked += 1
    failed += not ok
    print(f"{'ok  ' if ok else 'FAIL'} {kind}/{name} selects {', '.join(matched) or 'nothing'}")

if failed or not checked:
    sys.exit(f"{failed} of {checked} selectors do not match exactly one component")
