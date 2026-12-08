"""The extraction cache and the spend ledger of M1 (docs/evaluation-plan.md §4, §10).

The extraction proxy (proxy.py) answers mnemo's extraction requests from this
cache, so a second run makes no extraction calls. Every paid call of the run,
extraction, reader and judge, goes to one ledger, and no paid call starts once
the ledger reaches the budget.
"""

import contextlib
import hashlib
import json
import os
import tempfile
import threading
from collections.abc import Iterator
from dataclasses import dataclass
from pathlib import Path
from typing import Any

from mnemo_eval.models import ChatModel, Completion

PER_MILLION = 1_000_000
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
        self._reserved = 0.0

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
        self._check(0.0)

    @contextlib.contextmanager
    def reserve(self, usd: float) -> Iterator[None]:
        """Holds usd of the budget for one paid call, which must be recorded
        before the block ends. Calls in flight count against the budget, so
        concurrent calls cannot all pass the check and overspend it together.
        """
        with self._lock:
            self._check(self._reserved + usd)
            self._reserved += usd
        try:
            yield
        finally:
            with self._lock:
                self._reserved -= usd

    def _check(self, pending_usd: float) -> None:
        total = self.spent()["total"]
        if total >= self.budget_usd or total + pending_usd > self.budget_usd:
            raise BudgetExceededError(
                f"spent USD {total:.4f}, and USD {pending_usd:.4f} in calls about to start, "
                f"of a budget of USD {self.budget_usd:.2f}"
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
