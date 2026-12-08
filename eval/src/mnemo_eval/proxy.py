"""The extraction proxy of M1 (docs/evaluation-plan.md §4, §10).

mnemo extracts facts with the chat model that MNEMO_LLM_BASE_URL names. During
a run that URL is ExtractionProxy, an OpenAI-compatible endpoint on loopback
that forwards each request once with the operator's key and answers it again
from the cache, so a second run makes no extraction calls. It forwards only
mnemo's extraction requests: any other request would spend the operator's
key on a caller's prompt.
"""

import contextlib
import ipaddress
import json
import os
import re
import sys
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

from mnemo_eval.cache import (
    EXTRACTION,
    BudgetExceededError,
    ExtractionCache,
    Ledger,
    accepted,
    cache_key,
    usage_tokens,
)
from mnemo_eval.client import _NoRedirect

# mnemo's chat adapter gives up on a call after 30 s, but the proxy waits for
# a slow or rate-limited upstream longer than that and caches the answer when
# it comes, so the next run of that session finds it.
UPSTREAM_TIMEOUT_S = 120.0
RETRY_WITHIN_S = 90.0
BACKOFF_S = (2, 4, 8, 16, 30, 30)
RETRY_STATUS = frozenset({429, 500, 502, 503, 504})
# Gemini names the quota a 429 ran out of; a daily one does not refill by waiting.
DAILY_QUOTA = re.compile(r'"quotaId":\s*"([A-Za-z-]*PerDay[A-Za-z-]*)"')
# mnemo sends no max_tokens. The cap bounds what one call can cost, so the
# ledger can hold that much of the budget while the call is in flight; an
# extraction answer of M1 took about 300 output tokens, thinking included.
MAX_TOKENS = 8192
# mnemo's request bodies are at most 1 MiB, and its extraction request quotes
# them with the prompt and the schema.
MAX_BODY_BYTES = 4 << 20


def extraction_prompt(path: Path) -> str:
    """The system prompt mnemo sends: the prompt file without its version line
    and with LF line ends (internal/extract/extract.go)."""
    text = path.read_text(encoding="utf-8").replace("\r\n", "\n")
    return text.partition("\n")[2]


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


@dataclass(frozen=True)
class Extraction:
    """What an extraction request of mnemo carries: the protocol's model, the
    extraction prompt as its one system turn and a JSON schema answer format."""

    model: str
    prompt: str

    def problem(self, body: Any) -> str | None:
        """Why body is not such a request, or None."""
        if not isinstance(body, dict):
            return "the body is not a JSON object"
        if body.get("model") != self.model:
            return f"only model {self.model} is forwarded"
        messages = body.get("messages")
        system = [m for m in messages if m.get("role") == "system"] if _dicts(messages) else None
        if system != [{"role": "system", "content": self.prompt}]:
            return "only mnemo's extraction prompt is forwarded"
        response_format = body.get("response_format")
        if not isinstance(response_format, dict) or response_format.get("type") != "json_schema":
            return "only a json_schema response_format is forwarded"
        return None


def _dicts(value: Any) -> bool:
    return isinstance(value, list) and all(isinstance(m, dict) for m in value)


class ExtractionProxy:
    """Answers mnemo's extraction requests from the cache or from upstream."""

    def __init__(  # noqa: PLR0913 - the clock and sleep are the tests' seams
        self,
        cache: ExtractionCache,
        ledger: Ledger,
        upstream: Upstream,
        extraction: Extraction,
        *,
        sleep: Callable[[float], None] = time.sleep,
        clock: Callable[[], float] = time.monotonic,
    ) -> None:
        # A model without a price cannot be budgeted: refused before any call.
        ledger.prices.cost(extraction.model, 0, 0)
        self.cache, self.ledger, self.upstream = cache, ledger, upstream
        self.extraction = extraction
        self._sleep, self._clock = sleep, clock
        self.forwarded = 0
        self.daily_quota: str | None = None
        self._lock = threading.Lock()
        self._next_call = 0.0
        self._opener = urllib.request.build_opener(_NoRedirect)

    def answer(self, body: Any) -> tuple[int, dict[str, Any]]:
        """The status and JSON body that answer one chat request."""
        problem = self.extraction.problem(body)
        if problem:
            return _error(HTTPStatus.BAD_REQUEST, problem)
        key = cache_key(body)
        cached = self.cache.get(key)
        if cached is not None:
            self.ledger.record(EXTRACTION, self.extraction.model, usage_tokens(cached), cached=True)
            return HTTPStatus.OK, cached
        return self._forward(key, {**body, "max_tokens": MAX_TOKENS})

    def _forward(self, key: str, body: dict[str, Any]) -> tuple[int, dict[str, Any]]:
        if self.daily_quota:
            return _error(HTTPStatus.TOO_MANY_REQUESTS, f"daily quota {self.daily_quota} spent")
        model = self.extraction.model
        # Every byte counted as a token, every allowed output token spent.
        most = self.ledger.prices.cost(model, len(json.dumps(body)), MAX_TOKENS)
        try:
            with self.ledger.reserve(most):
                status, payload = self._call_with_retries(body)
                if status == HTTPStatus.OK and "usage" in payload:
                    self.ledger.record(EXTRACTION, model, usage_tokens(payload), cached=False)
        except BudgetExceededError as err:
            return _error(HTTPStatus.PAYMENT_REQUIRED, str(err))
        if status != HTTPStatus.OK:
            return status, payload
        if "usage" not in payload:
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


def is_loopback_host(host: str) -> bool:
    """Whether a Host header names the loopback interface, with or without port."""
    name = host.rpartition(":")[0] if re.search(r":\d*$", host) else host
    name = name.removeprefix("[").removesuffix("]")
    if name.lower() == "localhost":
        return True
    try:
        return ipaddress.ip_address(name).is_loopback
    except ValueError:
        return False


def _refusal(handler: BaseHTTPRequestHandler) -> tuple[int, dict[str, Any]] | None:
    """Why a request is refused before its body is read: any process or web page
    could otherwise spend the operator's key through the proxy."""
    if not handler.path.endswith("/chat/completions"):
        return _error(HTTPStatus.NOT_FOUND, "only POST .../chat/completions")
    # A web page whose DNS name it rebinds to 127.0.0.1 sends that name as Host.
    if not is_loopback_host(handler.headers.get("Host", "")):
        return _error(HTTPStatus.MISDIRECTED_REQUEST, "Host must name the loopback interface")
    # Any other type can be sent cross-origin without a CORS preflight.
    if handler.headers.get_content_type() != "application/json":
        return _error(HTTPStatus.UNSUPPORTED_MEDIA_TYPE, "Content-Type must be application/json")
    length = handler.headers.get("Content-Length", "")
    if not length.isdigit():
        return _error(HTTPStatus.LENGTH_REQUIRED, "Content-Length is required")
    if int(length) > MAX_BODY_BYTES:
        return _error(HTTPStatus.REQUEST_ENTITY_TOO_LARGE, "request body is too large")
    return None


def serve(proxy: ExtractionProxy, host: str, port: int) -> ThreadingHTTPServer:
    """An HTTP server on host:port that hands every chat request to proxy."""

    class Handler(BaseHTTPRequestHandler):
        def do_POST(self) -> None:  # noqa: N802 - the name http.server calls
            refusal = _refusal(self)
            if refusal:
                status, body = refusal
                self.close_connection = True
            else:
                status, body = self._answer()
            data = json.dumps(body).encode()
            # mnemo may have given up waiting; the answer is cached all the same.
            with contextlib.suppress(ConnectionError):
                self.send_response(status)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

        def _answer(self) -> tuple[int, dict[str, Any]]:
            raw = self.rfile.read(int(self.headers["Content-Length"]))
            try:
                body = json.loads(raw)
            except ValueError:
                return _error(HTTPStatus.BAD_REQUEST, "the body is not JSON")
            return proxy.answer(body)

        @override
        def log_message(self, format: str, *args: Any) -> None:  # noqa: A002
            """Silent: a line per request would bury the progress lines."""

    return ThreadingHTTPServer((host, port), Handler)
