"""The extraction cache and the spend ledger of M1 (docs/evaluation-plan.md §4, §10).

mnemo extracts facts with the chat model that MNEMO_LLM_BASE_URL names. During
a run that URL is ExtractionProxy, an OpenAI-compatible endpoint on loopback
that forwards each request once and answers it again from disk, so a second
run makes no extraction calls. Every paid call of the run, extraction, reader
and judge, goes to one ledger, and no paid call starts once the ledger reaches
the budget.
"""

import contextlib
import hashlib
import json
import os
import re
import sys
import tempfile
import threading
import time
import urllib.error
import urllib.request
from collections.abc import Callable, Mapping
from dataclasses import dataclass
from http import HTTPStatus
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any, override
from urllib.parse import urlsplit

from mnemo_eval.client import _NoRedirect
from mnemo_eval.models import ChatModel, Completion

PER_MILLION = 1_000_000
# mnemo's chat adapter gives up on a call after 30 s, but the proxy waits for
# a slow or rate-limited upstream longer than that and caches the answer when
# it comes, so the next run of that session finds it.
UPSTREAM_TIMEOUT_S = 120.0
RETRY_WITHIN_S = 90.0
BACKOFF_S = (2, 4, 8, 16, 30, 30)
RETRY_STATUS = frozenset({429, 500, 502, 503, 504})
# Gemini names the quota a 429 ran out of; a daily one does not refill by waiting.
DAILY_QUOTA = re.compile(r'"quotaId":\s*"([A-Za-z-]*PerDay[A-Za-z-]*)"')
EXTRACTION = "extraction"
# Finish reasons whose text mnemo's chat adapter rejects (internal/provider/chat.go).
REJECTED_FINISH = frozenset({"length", "content_filter"})
# The properties of a fact in the answer schema (internal/extract/extract.go).
STRINGS = ("subject", "predicate", "object", "statement", "valid_from", "valid_to")
FACT_TYPES: dict[str, tuple[type, ...]] = dict.fromkeys(STRINGS, (str,))
FACT_TYPES |= {"object_is_entity": (bool,), "confidence": (int, float), "source_seq": (list,)}


class BudgetExceededError(Exception):
    """The ledger reached the budget: no paid call may start."""


def cache_key(body: dict[str, Any]) -> str:
    """SHA-256 of (session content, prompt id, model) of a chat request.

    The prompt id is the SHA-256 of the system turn and the answer schema. The
    session content is every other turn: mnemo's user turn, which carries the
    session date and the occurred_at of each message, so an answer is reused
    only for the same session on the same dates, never with other dates.
    """
    messages = body.get("messages", [])
    system = [m.get("content") for m in messages if m.get("role") == "system"]
    session = [m for m in messages if m.get("role") != "system"]
    prompt_id = _sha256([system, body.get("response_format")])
    return _sha256([session, prompt_id, body.get("model")])


def _sha256(value: Any) -> str:
    return hashlib.sha256(json.dumps(value, sort_keys=True).encode()).hexdigest()


def accepted(payload: dict[str, Any]) -> bool:
    """Whether mnemo accepts the answer and its usage is known.

    Only such an answer is cached, as a cached rejection would fail that session
    on every later run. mnemo rejects it in its chat adapter, or in parse
    (internal/extract/extract.go) when it does not follow the answer schema.
    """
    choice = (payload.get("choices") or [{}])[0]
    message = choice.get("message") or {}
    rejected = choice.get("finish_reason") in REJECTED_FINISH or message.get("refusal")
    return "usage" in payload and not rejected and _follows_schema(message.get("content"))


def _follows_schema(text: Any) -> bool:
    try:
        answer = json.loads(text)
    except (TypeError, ValueError):
        return False
    facts = answer.get("facts") if isinstance(answer, dict) and len(answer) == 1 else None
    return isinstance(facts, list) and all(_is_fact(f) for f in facts)


def _is_fact(fact: Any) -> bool:
    """Every property of the schema, of its JSON type; null counts as missing."""
    keys = fact.keys() if isinstance(fact, dict) else None
    typed = keys == FACT_TYPES.keys() and all(type(fact[k]) in t for k, t in FACT_TYPES.items())
    return typed and all(type(seq) is int for seq in fact["source_seq"])


def usage_tokens(payload: dict[str, Any]) -> tuple[int, int]:
    """Input and output tokens of a chat completion; output includes thinking."""
    usage = payload["usage"]
    prompt = int(usage["prompt_tokens"])
    total = int(usage.get("total_tokens") or prompt + usage["completion_tokens"])
    return prompt, total - prompt


class ExtractionCache:
    """Chat completions on disk, one JSON file per cache key."""

    def __init__(self, root: Path) -> None:
        self.root = root

    def _path(self, key: str) -> Path:
        return self.root / key[:2] / f"{key}.json"

    def get(self, key: str) -> dict[str, Any] | None:
        path = self._path(key)
        return json.loads(path.read_text(encoding="utf-8")) if path.exists() else None

    def put(self, key: str, payload: dict[str, Any]) -> None:
        path = self._path(key)
        path.parent.mkdir(parents=True, exist_ok=True)
        # One temporary file per writer: two requests for one key may overlap.
        with tempfile.NamedTemporaryFile(
            "w", encoding="utf-8", dir=path.parent, suffix=".tmp", delete=False
        ) as tmp:
            tmp.write(json.dumps(payload))
        os.replace(tmp.name, path)

    def entries(self) -> list[dict[str, Any]]:
        return [json.loads(p.read_text(encoding="utf-8")) for p in self.root.glob("*/*.json")]


@dataclass(frozen=True)
class Prices:
    """USD per million tokens of each model, from the protocol's dated list."""

    table: dict[str, dict[str, float]]

    def cost(self, model: str, input_tokens: int, output_tokens: int) -> float:
        if model not in self.table:
            raise ValueError(f"the protocol's price list has no price for {model}")
        price = self.table[model]
        return (input_tokens * price["input"] + output_tokens * price["output"]) / PER_MILLION


class Ledger:
    """One JSON line per model call; cached calls cost nothing.

    Each process writes its own file, directory/<name>.jsonl, so that the
    proxy and a run never append to one file at once; the ledger is every
    file of the directory.
    """

    def __init__(self, directory: Path, name: str, prices: Prices, budget_usd: float) -> None:
        self.directory = directory
        self.path = directory / f"{name}.jsonl"
        self.prices = prices
        self.budget_usd = budget_usd
        self._lock = threading.Lock()

    def record(self, role: str, model: str, tokens: tuple[int, int], cached: bool) -> None:
        self.prices.cost(model, *tokens)  # a model without a price cannot be budgeted
        row = {"role": role, "model": model, "input_tokens": tokens[0]}
        row |= {"output_tokens": tokens[1], "cached": cached}
        with self._lock:
            self.path.parent.mkdir(parents=True, exist_ok=True)
            with self.path.open("a", encoding="utf-8", newline="\n") as f:
                f.write(json.dumps(row) + "\n")

    def rows(self) -> list[dict[str, Any]]:
        """Every complete line; the last line of a file that another process is
        still writing has no newline yet and is left out."""
        paths = sorted(self.directory.glob("*.jsonl"))
        lines = [line for p in paths for line in p.read_text(encoding="utf-8").split("\n")[:-1]]
        return [json.loads(line) for line in lines if line]

    def spent(self) -> dict[str, float]:
        """USD spent per role, and in total, at the price list."""
        out: dict[str, float] = {}
        for r in self.rows():
            if not r["cached"]:
                cost = self.prices.cost(r["model"], r["input_tokens"], r["output_tokens"])
                out[r["role"]] = out.get(r["role"], 0.0) + cost
        out["total"] = sum(out.values())
        return out

    def check(self) -> None:
        """Raises BudgetExceededError once the ledger reaches the budget."""
        total = self.spent()["total"]
        if total >= self.budget_usd:
            raise BudgetExceededError(
                f"spent USD {total:.4f} of a budget of USD {self.budget_usd:.2f}"
            )


class MeteredModel:
    """A ChatModel whose calls are checked against and recorded in the ledger."""

    def __init__(self, model: ChatModel, name: str, role: str, ledger: Ledger) -> None:
        # A model without a price cannot be budgeted: refused before any call.
        ledger.prices.cost(name, 0, 0)
        self._model, self._name, self._role, self._ledger = model, name, role, ledger

    def complete(self, prompt: str, max_tokens: int | None = None) -> Completion:
        self._ledger.check()
        reply = self._model.complete(prompt, max_tokens)
        tokens = (reply.input_tokens, reply.output_tokens)
        self._ledger.record(self._role, self._name, tokens, cached=False)
        return reply


@dataclass(frozen=True)
class Upstream:
    """The extraction model's OpenAI-compatible endpoint, called at most once
    every min_interval_s seconds, the pace its requests-per-minute quota allows."""

    base_url: str
    api_key: str
    min_interval_s: float = 0.0


def open_upstream(
    env_prefix: str, min_interval_s: float, env: Mapping[str, str] = os.environ
) -> Upstream:
    """The endpoint that <env_prefix>_BASE_URL and _API_KEY name."""
    base_url = env.get(f"{env_prefix}_BASE_URL", "")
    parts = urlsplit(base_url)
    # urllib openers also open file:// and ftp:// URLs.
    if parts.scheme not in ("http", "https") or not parts.netloc:
        raise ValueError(f"{env_prefix}_BASE_URL must be an http or https URL")
    return Upstream(base_url, env.get(f"{env_prefix}_API_KEY", ""), min_interval_s)


class ExtractionProxy:
    """Answers POST .../chat/completions from the cache or from upstream."""

    def __init__(
        self,
        cache: ExtractionCache,
        ledger: Ledger,
        upstream: Upstream,
        sleep: Callable[[float], None] = time.sleep,
        clock: Callable[[], float] = time.monotonic,
    ) -> None:
        self.cache, self.ledger, self.upstream = cache, ledger, upstream
        self._sleep, self._clock = sleep, clock
        self.forwarded = 0
        self.daily_quota: str | None = None
        self._lock = threading.Lock()
        self._next_call = 0.0
        self._opener = urllib.request.build_opener(_NoRedirect)

    def answer(self, body: dict[str, Any]) -> tuple[int, dict[str, Any]]:
        """The status and JSON body that answer one chat request."""
        key = cache_key(body)
        model = str(body.get("model"))
        cached = self.cache.get(key)
        if cached is not None:
            self.ledger.record(EXTRACTION, model, usage_tokens(cached), cached=True)
            return HTTPStatus.OK, cached
        return self._forward(key, model, body)

    def _forward(self, key: str, model: str, body: dict[str, Any]) -> tuple[int, dict[str, Any]]:
        if self.daily_quota:
            return _error(HTTPStatus.TOO_MANY_REQUESTS, f"daily quota {self.daily_quota} spent")
        try:
            self.ledger.prices.cost(model, 0, 0)
        except ValueError as err:
            return _error(HTTPStatus.BAD_REQUEST, str(err))
        try:
            self.ledger.check()
        except BudgetExceededError as err:
            return _error(HTTPStatus.PAYMENT_REQUIRED, str(err))
        status, payload = self._call_with_retries(body)
        if status != HTTPStatus.OK:
            return status, payload
        if "usage" in payload:
            self.ledger.record(EXTRACTION, model, usage_tokens(payload), cached=False)
        else:
            print("extraction-proxy: upstream answer without usage, not counted", file=sys.stderr)
        if accepted(payload):
            self.cache.put(key, payload)
        return status, payload

    def _call_with_retries(self, body: dict[str, Any]) -> tuple[int, dict[str, Any]]:
        """Retries 429 and 5xx; a daily quota still spent after every retry stops
        all further calls, as a single 429 may name it before it is spent."""
        deadline = self._clock() + RETRY_WITHIN_S
        for wait in (*BACKOFF_S, None):
            status, raw = self._call(body)
            if status == HTTPStatus.OK:
                return status, json.loads(raw)
            quota = _daily_quota(status, raw)
            print(
                f"extraction-proxy: upstream answered HTTP {status} {quota or ''}", file=sys.stderr
            )
            if status not in RETRY_STATUS or wait is None or self._clock() + wait > deadline:
                break
            self._sleep(wait)
        if quota:
            self.daily_quota = quota
            print(f"extraction-proxy: daily quota {quota} spent", file=sys.stderr)
            return _error(status, f"daily quota {quota} spent")
        return _error(status, "upstream error")

    def _pace(self) -> None:
        """Waits for the next free slot of the upstream's pace and takes it."""
        with self._lock:
            start = max(self._clock(), self._next_call)
            self._next_call = start + self.upstream.min_interval_s
            self.forwarded += 1
        self._sleep(max(0.0, start - self._clock()))

    def _call(self, body: dict[str, Any]) -> tuple[int, bytes]:
        """One paced upstream call: its status and body; 502 without an answer."""
        self._pace()
        req = urllib.request.Request(  # noqa: S310 - Upstream is checked by open_upstream
            self.upstream.base_url.rstrip("/") + "/chat/completions",
            data=json.dumps(body).encode(),
            headers={
                "Content-Type": "application/json",
                "Authorization": f"Bearer {self.upstream.api_key}",
            },
            method="POST",
        )
        try:
            with self._opener.open(req, timeout=UPSTREAM_TIMEOUT_S) as resp:
                return resp.status, resp.read()
        except urllib.error.HTTPError as err:
            with err:
                return err.code, err.read()
        except OSError as err:
            print(f"extraction-proxy: no answer: {type(err).__name__}", file=sys.stderr)
            return HTTPStatus.BAD_GATEWAY, b""


def _daily_quota(status: int, raw: bytes) -> str | None:
    if status != HTTPStatus.TOO_MANY_REQUESTS:
        return None
    match = DAILY_QUOTA.search(raw.decode(errors="replace"))
    return match.group(1) if match else None


def _error(status: int, message: str) -> tuple[int, dict[str, Any]]:
    """An OpenAI-style error body; never the upstream's, which may quote the request."""
    return status, {"error": {"code": HTTPStatus(status).phrase, "message": message}}


def serve(proxy: ExtractionProxy, host: str, port: int) -> ThreadingHTTPServer:
    """An HTTP server on host:port that hands every chat request to proxy."""

    class Handler(BaseHTTPRequestHandler):
        def do_POST(self) -> None:  # noqa: N802 - the name http.server calls
            if not self.path.endswith("/chat/completions"):
                status, body = _error(HTTPStatus.NOT_FOUND, "only POST .../chat/completions")
            else:
                length = int(self.headers.get("Content-Length", "0"))
                status, body = proxy.answer(json.loads(self.rfile.read(length)))
            data = json.dumps(body).encode()
            # mnemo may have given up waiting; the answer is cached all the same.
            with contextlib.suppress(ConnectionError):
                self.send_response(status)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

        @override
        def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
            """Silent: a line per request would bury the progress lines."""

    return ThreadingHTTPServer((host, port), Handler)


def ingestion_cost(cache: ExtractionCache, prices: Prices, sessions: int) -> dict[str, Any]:
    """What extracting every answer in the cache costs, in total and per session.

    Valid when the cache holds the ingestion of one split only: its entries
    are then every accepted extraction call of that split's sessions, repairs
    included. An answer mnemo rejects is paid and not cached: the ledger's
    spend counts it, this cost does not.
    """
    entries = cache.entries()
    tokens = [usage_tokens(e) for e in entries]
    total = sum(prices.cost(e["model"], *t) for e, t in zip(entries, tokens, strict=True))
    return {
        "sessions": sessions,
        "extraction_requests": len(entries),
        "input_tokens": sum(t[0] for t in tokens),
        "output_tokens": sum(t[1] for t in tokens),
        "cost_usd_total": total,
        "cost_usd_per_session": total / sessions if sessions else None,
    }
