"""Command line of the evaluation harness: mnemo-eval."""

import argparse
import dataclasses
import json
import secrets
import sys
import threading
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from typing import Any

import yaml

from mnemo_eval import cache, pipeline, proxy, report
from mnemo_eval.client import MnemoClient, MnemoError
from mnemo_eval.datasets import longmemeval
from mnemo_eval.models import ModelError

# The mnemo service of docker-compose.yml.
BASE_URL = "http://127.0.0.1:8080"
# Commands run from the repository root (CONTRIBUTING.md).
DEFAULT_PROTOCOL = Path("eval/config/protocol.yaml")
ERRORS = (
    MnemoError,
    ModelError,
    cache.BudgetExceededError,
    ValueError,
    KeyError,
    OSError,
    yaml.YAMLError,
)
# The M1 experiment (docs/plan/tasks.md, T-011): its arms, its questions and
# its spending cap in USD at the protocol's price list.
M1_ARMS = ("B0", "B1", "B2", "M")
M1_QUESTIONS = 60
M1_BUDGET_USD = 12.0
# mnemo extracts with the model of these variables; the proxy calls it.
EXTRACTION_ENV = "MNEMO_LLM"
# The prompt mnemo extracts with; the proxy forwards no other.
EXTRACTION_PROMPT = Path("internal/extract/prompts/extract_v1.txt")
LEDGER = "ledger"
EXTRACTIONS = "extraction"


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(prog="mnemo-eval")
    commands = parser.add_subparsers(dest="command", required=True)
    run = commands.add_parser("run", help="run arms of a protocol and write their results")
    run.add_argument("--protocol", required=True, type=Path, help="protocol YAML file")
    run.add_argument("--arms", required=True, help='comma separated arm names, or "all"')
    run.add_argument("--split", help="only the questions of this split of the protocol")
    run.add_argument("--cache", type=Path, help="M1 cache directory: meter reader and judge")
    proxy = commands.add_parser("extraction-proxy", help="serve the extraction cache to mnemo")
    proxy.add_argument("--protocol", required=True, type=Path, help="protocol YAML file")
    proxy.add_argument("--cache", required=True, type=Path, help="M1 cache directory")
    proxy.add_argument("--port", type=int, default=8091, help="port on 127.0.0.1")
    proxy.add_argument("--min-interval", type=float, default=0.0, help="seconds between calls")
    m1 = commands.add_parser("summarize-m1", help="write the summary of the M1 experiment")
    m1.add_argument("--protocol", required=True, type=Path, help="protocol YAML file")
    m1.add_argument("--split", required=True, help="split the arms ran on")
    m1.add_argument("--cache", required=True, type=Path, help="M1 cache directory")
    m1.add_argument("--out", required=True, type=Path, help="summary.json to write")
    warm = commands.add_parser("warm-cache", help="ingest a split to fill the extraction cache")
    warm.add_argument("--protocol", required=True, type=Path, help="protocol YAML file")
    warm.add_argument("--split", required=True, help="split to ingest")
    warm.add_argument("--workers", type=int, default=2, help="questions ingested at once")
    check = commands.add_parser("check-m1", help="fail unless a summary completes M1")
    check.add_argument("summary", type=Path, help="summary.json of summarize-m1")
    fetch = commands.add_parser("fetch", help="download the datasets and check their SHA-256")
    fetch.add_argument("--protocol", default=DEFAULT_PROTOCOL, type=Path, help="protocol YAML file")
    rep = commands.add_parser("report", help="write summary.json and the results table")
    rep.add_argument("--out", required=True, type=Path, help="directory of the report")
    rep.add_argument("--protocol", default=DEFAULT_PROTOCOL, type=Path, help="protocol YAML file")
    verify = commands.add_parser(
        "verify-protocol", help="fail if a results directory mixes protocol ids"
    )
    verify.add_argument("dir", type=Path, help="directory of runs or results")
    args = parser.parse_args(argv)
    try:
        return _dispatch(args)
    except ERRORS as err:
        print(f"mnemo-eval: {type(err).__name__}: {err}", file=sys.stderr)
        return 1


def _dispatch(args: argparse.Namespace) -> int:
    commands = {
        "fetch": lambda: _fetch(args.protocol),
        "report": lambda: _report(args.protocol, args.out),
        "verify-protocol": lambda: _verify(args.dir),
        "extraction-proxy": lambda: _proxy(args.protocol, args.cache, args.port, args.min_interval),
        "summarize-m1": lambda: _summarize_m1(args.protocol, args.split, args.cache, args.out),
        "warm-cache": lambda: _warm(args.protocol, args.split, args.workers),
        "check-m1": lambda: _check_m1(args.summary),
        "run": lambda: _run(args.protocol, args.arms.split(","), args.split, args.cache),
    }
    return commands[args.command]()


def _run(protocol: Path, arm_names: list[str], split: str | None, cache_dir: Path | None) -> int:
    spec = pipeline.load_protocol(protocol)
    arms = pipeline.select_arms(spec, arm_names)
    questions = pipeline.load_questions(spec, split)
    backends = pipeline.open_backends(spec, MnemoClient(BASE_URL))
    if cache_dir is not None:
        backends = _metered(spec, backends, _ledger(spec, cache_dir, "models"))
    paths = pipeline.run(spec, arms, questions, backends, _runs_dir(protocol))
    print(f"protocol {spec.id}")
    print(f"{'arm':<6} {'correct':>9}  results")
    for name, path in paths.items():
        rows = pipeline.read_rows(path)
        correct = sum(r["correct"] for r in rows)
        print(f"{name:<6} {correct:>4}/{len(rows):<4}  {path}")
    return 0


def _runs_dir(protocol: Path) -> Path:
    # Protocols live in eval/config; runs go to eval/runs.
    return protocol.resolve().parent.parent / "runs"


def _report(protocol: Path, out: Path) -> int:
    spec = pipeline.load_protocol(protocol)
    summary = report.summarize(spec, report.load_runs(spec, _runs_dir(protocol)))
    for path in report.write(summary, out):
        print(path)
    return 0


def _verify(directory: Path) -> int:
    checked, problems = report.verify_protocol(directory)
    for problem in problems:
        print(f"mnemo-eval: {problem}", file=sys.stderr)
    print(f"{checked} result directories under {directory}, {len(problems)} problems")
    return 1 if problems else 0


def _fetch(protocol: Path) -> int:
    data = longmemeval.load_data_protocol(protocol)
    unpinned = []
    for name, f in data.files.items():
        got = longmemeval.download(f)
        print(f"{name}: {f.path} sha256 {got}")
        if not f.sha256:
            unpinned.append(name)
    if unpinned:
        print(f"mnemo-eval: pin the sha256 of {', '.join(unpinned)} in {protocol}", file=sys.stderr)
        return 1
    _describe(longmemeval.load_longmemeval(data.files["longmemeval_s"].path), data.seed)
    return 0


def _describe(questions: list[longmemeval.Question], seed: int) -> None:
    abstention = sum(q.is_abstention for q in questions)
    print(f"longmemeval_s: {len(questions)} questions, {abstention} abstention")
    print(f"{'type':<26} {'questions':>9} {'abstention':>10} {'dev60':>5}")
    dev = longmemeval.split(questions, "dev60", seed)
    for qtype in sorted({q.type for q in questions}):
        of_type = [q for q in questions if q.type == qtype]
        abs_count = sum(q.is_abstention for q in of_type)
        dev_count = sum(q.type == qtype for q in dev)
        print(f"{qtype:<26} {len(of_type):>9} {abs_count:>10} {dev_count:>5}")
    sizes = {name: len(longmemeval.split(questions, name, seed)) for name in longmemeval.SPLITS}
    print("splits: " + ", ".join(f"{name} {n}" for name, n in sizes.items()))
    rep = longmemeval.session_repetition(questions)
    print(
        f"sessions whose content repeats in another question (A-6): {rep.repeated} of "
        f"{rep.sessions} ({rep.repeated / rep.sessions:.1%}); {rep.distinct} distinct, so a "
        f"cache by content skips {1 - rep.distinct / rep.sessions:.1%} of the ingestions"
    )


def _ledger(spec: pipeline.Spec, cache_dir: Path, name: str) -> cache.Ledger:
    prices = cache.Prices(spec.prices.get("usd_per_million_tokens", {}))
    return cache.Ledger(cache_dir / LEDGER, name, prices, M1_BUDGET_USD)


def _metered(
    spec: pipeline.Spec, backends: pipeline.Backends, ledger: cache.Ledger
) -> pipeline.Backends:
    """The backends with reader and judge checked against and recorded in ledger."""
    reader = cache.MeteredModel(backends.reader, spec.reader.model, "reader", ledger)
    judge = cache.MeteredModel(backends.judge, spec.judge.model, "judge", ledger)
    return dataclasses.replace(backends, reader=reader, judge=judge)


def _proxy(protocol: Path, cache_dir: Path, port: int, min_interval_s: float) -> int:
    spec = pipeline.load_protocol(protocol)
    # The extractor is the reader's model: both come from MNEMO_LLM_MODEL.
    extraction = proxy.Extraction(spec.reader.model, proxy.extraction_prompt(EXTRACTION_PROMPT))
    forwarder = proxy.ExtractionProxy(
        cache.ExtractionCache(cache_dir / EXTRACTIONS),
        _ledger(spec, cache_dir, cache.EXTRACTION),
        proxy.open_upstream(EXTRACTION_ENV, min_interval_s),
        extraction,
    )
    server = proxy.serve(forwarder, "127.0.0.1", port)
    print(f"extraction-proxy on http://127.0.0.1:{port}/v1, cache {cache_dir}", flush=True)
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        server.server_close()
    print(f"extraction-proxy: {forwarder.forwarded} upstream calls", flush=True)
    return 0


def _summarize_m1(protocol: Path, split: str, cache_dir: Path, out: Path) -> int:
    """The report of the arms on split, with what ingesting it cost and what M1 spent."""
    spec = pipeline.load_protocol(protocol)
    runs = report.load_runs(spec, _runs_dir(protocol))
    questions = pipeline.load_questions(spec, split)
    answered = {r["question_id"] for rows in runs.values() for r in rows}
    if answered != {q.id for q in questions}:
        raise ValueError(f"the runs of protocol {spec.id} do not answer exactly split {split}")
    ledger = _ledger(spec, cache_dir, "models")
    summary = report.summarize(spec, runs)
    summary["split"] = split
    summary["ingestion"] = cache.ingestion_cost(
        cache.ExtractionCache(cache_dir / EXTRACTIONS), ledger.prices, _ingested(questions)
    )
    summary["spent_usd"] = ledger.spent() | {"budget": M1_BUDGET_USD}
    summary["calls"] = _calls(ledger.rows())
    out.parent.mkdir(parents=True, exist_ok=True)
    out.write_text(json.dumps(summary, indent=2) + "\n", encoding="utf-8", newline="\n")
    print(out)
    return 0


def _ingested(questions: list[longmemeval.Question]) -> int:
    """Sessions pipeline.ingest sends: those with a message that is not empty."""
    return sum(any(m["content"] for m in s.messages) for q in questions for s in q.sessions)


def _calls(rows: list[dict[str, Any]]) -> dict[str, dict[str, int]]:
    """Model calls per role of the ledger: paid, and answered from the cache."""
    out: dict[str, dict[str, int]] = {}
    for r in rows:
        counts = out.setdefault(r["role"], {"paid": 0, "cached": 0})
        counts["cached" if r["cached"] else "paid"] += 1
    return out


class TolerantClient:
    """A MnemoClient whose remember counts a failed session instead of raising."""

    def __init__(self, client: MnemoClient) -> None:
        self._client = client
        self._lock = threading.Lock()
        self.ok = self.failed = 0

    def remember(
        self, subject: str, session_id: str, messages: list[dict[str, Any]], wait: bool = True
    ) -> None:
        try:
            self._client.remember(subject, session_id, messages, wait)
            ok = True
        except MnemoError:
            ok = False
        with self._lock:
            self.ok += ok
            self.failed += not ok


def warm(questions: list[longmemeval.Question], client: TolerantClient, workers: int) -> None:
    """Ingests every question as a run would, under fresh subjects, so that the
    extraction proxy caches each session; a session that fails is skipped."""
    run_id = secrets.token_hex(4)
    subjects = [f"warm-{run_id}-{q.id}" for q in questions]
    with ThreadPoolExecutor(workers) as pool:
        # Consumed, so that an error other than a failed session is raised.
        list(pool.map(pipeline.ingest, [client] * len(questions), subjects, questions))


def _warm(protocol: Path, split: str, workers: int) -> int:
    spec = pipeline.load_protocol(protocol)
    client = TolerantClient(MnemoClient(BASE_URL))
    warm(pipeline.load_questions(spec, split), client, workers)
    print(f"{client.ok} sessions ingested, {client.failed} failed; rerun while any fails")
    return 1 if client.failed else 0


def _check_m1(path: Path) -> int:
    summary = json.loads(path.read_text(encoding="utf-8"))
    problems = m1_problems(summary)
    for problem in problems:
        print(f"mnemo-eval: {problem}", file=sys.stderr)
    if problems:
        return 1
    arms = summary["arms"]
    m, b2 = arms["M"]["accuracy"], arms["B2"]["accuracy"]
    print(f"M - B2: {(m - b2) * 100:+.1f} points (M {m:.1%}, B2 {b2:.1%})")
    ingestion, spent = summary["ingestion"], summary["spent_usd"]
    print(
        f"ingestion: USD {ingestion['cost_usd_per_session']:.6f} per session, "
        f"{ingestion['sessions']} sessions"
    )
    print(f"spent: USD {spent['total']:.4f} of USD {spent['budget']:.2f}")
    return 0


def m1_problems(summary: dict[str, Any]) -> list[str]:
    """What keeps a summary from completing M1; empty when nothing does."""
    arms = summary.get("arms", {})
    problems = [f"arm {name} is missing" for name in M1_ARMS if name not in arms]
    problems += [
        f"arm {name} has {arms[name]['questions']} questions, fewer than {M1_QUESTIONS}"
        for name in M1_ARMS
        if name in arms and arms[name]["questions"] < M1_QUESTIONS
    ]
    if summary.get("ingestion", {}).get("cost_usd_per_session") is None:
        problems.append("the ingestion cost per session is missing")
    if summary.get("spent_usd", {}).get("total") is None:
        problems.append("the total spent is missing")
    return problems
