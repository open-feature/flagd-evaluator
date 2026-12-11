"""Golden results shared by the evaluator tests.

``tests/fixtures/evaluation-golden.jsonl`` holds the core's results, generated
by ``tests/golden_results_tests.rs`` (see "Golden results" in ARCHITECTURE.md).
Every Python evaluator is compared with it: see ``test_golden_results.py``.
"""

import json
from pathlib import Path
from typing import Callable

ROOT = Path(__file__).resolve().parents[2]


def load_golden() -> dict:
    """Read the JSON Lines golden file (a header with the contexts, then one
    result per line, in configuration order, then by flag, then by context) into
    {"contexts": [...], "configs": [{"path", "results": {flag: [result per context]}}]}."""
    header, *lines = (ROOT / "tests" / "fixtures" / "evaluation-golden.jsonl").read_text().splitlines()
    golden = {**json.loads(header), "configs": []}
    for text in lines:
        line = json.loads(text)
        if not golden["configs"] or golden["configs"][-1]["path"] != line["path"]:
            golden["configs"].append({"path": line["path"], "results": {}})
        golden["configs"][-1]["results"].setdefault(line["flag"], []).append(line["result"])
    return golden


GOLDEN = load_golden()


def canonical(result: dict) -> str:
    """The JSON text with sorted keys, an empty flagMetadata dropped.

    Metadata is compared as a dict (the core serializes it from a hash map in
    no fixed order); the JSON text tells apart values Python's == does not
    (True vs 1, 1 vs 1.0).
    """
    if result.get("flagMetadata") == {}:
        result = {k: v for k, v in result.items() if k != "flagMetadata"}
    return json.dumps(result, sort_keys=True)


def testbed_present() -> bool:
    """Whether every golden config is there (the testbed submodule is checked out)."""
    return all((ROOT / config["path"]).exists() for config in GOLDEN["configs"])


def min_checks() -> int:
    """A floor for the number of comparisons, so that a run cannot pass vacuously."""
    return 1000 if testbed_present() else 50


def golden_mismatches(
    load: Callable[[str, str], None],
    evaluate: Callable[[str, dict], dict],
) -> tuple:
    """Evaluate every flag of every golden config against every golden context
    and compare with the golden results. Configs of a testbed that isn't checked
    out are skipped.

    ``load(path, text)`` loads the configuration (``path`` relative to the
    repository, ``text`` its JSON) into the evaluator; ``evaluate(flag,
    context)`` returns the evaluator's result dict. Returns (mismatches, number
    of checks); a mismatch is (path, flag, context, got, want).
    """
    mismatches = []
    checked = 0
    for config in GOLDEN["configs"]:
        path = ROOT / config["path"]
        if not path.exists():
            continue
        load(config["path"], path.read_text())
        for key, expected in config["results"].items():
            for context, want in zip(GOLDEN["contexts"], expected):
                # The wrappers report the core's FALLBACK as DEFAULT. The
                # core's own FALLBACK never has a variant; a FALLBACK with
                # one is a `resolve` rule's reason, passed through.
                if want["reason"] == "FALLBACK" and "variant" not in want:
                    want = {**want, "reason": "DEFAULT"}
                got = evaluate(key, context or {})
                if canonical(got) != canonical(want):
                    mismatches.append((config["path"], key, context, got, want))
                checked += 1
    return mismatches, checked
