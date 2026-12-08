import json
import threading
import urllib.request
from http import HTTPStatus
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

import pytest

from mnemo_eval import cache, cli
from mnemo_eval.client import MnemoClient, MnemoError
from mnemo_eval.datasets.longmemeval import Question, Session
from mnemo_eval.models import Completion

MODEL = "gemini-3.1-flash-lite"
SESSIONS = 3
TOY_SESSIONS = 3  # the sessions of fixtures/toy.json
PRICES = cache.Prices({MODEL: {"input": 0.25, "output": 1.50}})
DAILY_429 = (
    b'[{"error": {"code": 429, "status": "RESOURCE_EXHAUSTED", "details": [{"violations": '
    b'[{"quotaId": "GenerateRequestsPerDayPerProjectPerModel-FreeTier"}]}]}}]'
)


def completion(text='{"facts": []}', prompt_tokens=1000, total_tokens=1200, finish_reason="stop"):
    message = {"role": "assistant", "content": text}
    usage = {"prompt_tokens": prompt_tokens, "completion_tokens": total_tokens - prompt_tokens}
    return {
        "model": MODEL,
        "choices": [{"index": 0, "message": message, "finish_reason": finish_reason}],
        "usage": usage | {"total_tokens": total_tokens},
    }


def request(user='{"session_date": "2023-05-20 (Saturday)"}', system="extract", model=MODEL):
    return {
        "model": model,
        "messages": [{"role": "system", "content": system}, {"role": "user", "content": user}],
        "temperature": 0,
        "response_format": {"type": "json_schema", "json_schema": {"name": "facts"}},
    }


@pytest.fixture
def upstream():
    """An OpenAI-compatible endpoint that answers with its scripted replies, in order."""
    replies, calls = [], []

    class Handler(BaseHTTPRequestHandler):
        def do_POST(self):
            calls.append(json.loads(self.rfile.read(int(self.headers["Content-Length"]))))
            status, body = replies.pop(0) if replies else (200, json.dumps(completion()).encode())
            self.send_response(status)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, format, *args):
            pass

    server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    yield f"http://127.0.0.1:{server.server_address[1]}/v1", replies, calls
    server.shutdown()
    server.server_close()


def new_proxy(tmp_path, base_url, budget=12.0, sleeps=None):
    ledger = cache.Ledger(tmp_path / "ledger", "extraction", PRICES, budget)
    return cache.ExtractionProxy(
        cache.ExtractionCache(tmp_path / "extraction"),
        ledger,
        cache.Upstream(base_url, "test-key"),
        sleep=(sleeps.append if sleeps is not None else lambda s: None),
        clock=lambda: 0.0,
    )


def test_second_run_makes_no_extraction_calls(tmp_path, upstream):
    base_url, _, calls = upstream
    sessions = [request(user=f'{{"new_messages": [{n}]}}') for n in range(SESSIONS)]
    first = [new_proxy(tmp_path, base_url).answer(body) for body in sessions]
    assert len(calls) == SESSIONS
    # A second run: a new proxy over the same cache directory.
    second = [new_proxy(tmp_path, base_url).answer(body) for body in sessions]
    assert len(calls) == SESSIONS
    assert second == first


def test_proxy_serves_chat_completions_over_http(tmp_path, upstream):
    base_url, _, calls = upstream
    server = cache.serve(new_proxy(tmp_path, base_url), "127.0.0.1", 0)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    try:
        req = urllib.request.Request(
            f"http://127.0.0.1:{server.server_address[1]}/v1/chat/completions",
            data=json.dumps(request()).encode(),
            headers={"Content-Type": "application/json"},
        )
        with urllib.request.urlopen(req, timeout=5) as resp:  # noqa: S310 - http on loopback
            assert json.load(resp) == completion()
    finally:
        server.shutdown()
        server.server_close()
    assert calls == [request()]


def test_cache_key_is_session_content_prompt_and_model():
    key = cache.cache_key(request())
    assert cache.cache_key(request()) == key
    assert cache.cache_key({**request(), "temperature": 1}) == key
    others = [
        request(user='{"session_date": "2023-05-21 (Sunday)"}'),
        request(system="extract v2"),
        request(model="other-model"),
        {**request(), "response_format": {"type": "json_object"}},
    ]
    assert len({key, *(cache.cache_key(body) for body in others)}) == len(others) + 1


def test_ledger_records_paid_and_cached_extraction(tmp_path, upstream):
    base_url, _, _ = upstream
    proxy = new_proxy(tmp_path, base_url)
    proxy.answer(request())
    proxy.answer(request())
    rows = proxy.ledger.rows()
    assert [(r["role"], r["cached"]) for r in rows] == [("extraction", False), ("extraction", True)]
    assert (rows[0]["input_tokens"], rows[0]["output_tokens"]) == (1000, 200)
    assert proxy.ledger.spent()["total"] == pytest.approx((1000 * 0.25 + 200 * 1.50) / 1e6)


def test_budget_reached_stops_extraction_calls(tmp_path, upstream):
    base_url, _, calls = upstream
    proxy = new_proxy(tmp_path, base_url, budget=0.0005)
    assert proxy.answer(request(user="a"))[0] == HTTPStatus.OK
    status, body = proxy.answer(request(user="b"))
    assert status == HTTPStatus.PAYMENT_REQUIRED
    assert "budget" in body["error"]["message"]
    assert len(calls) == 1


def test_metered_model_records_tokens_and_stops_at_budget(tmp_path):
    class Reader:
        def complete(self, prompt, max_tokens=None):
            return Completion("ok", input_tokens=4000, output_tokens=0)

    ledger = cache.Ledger(tmp_path / "ledger", "models", PRICES, budget_usd=0.001)
    reader = cache.MeteredModel(Reader(), MODEL, "reader", ledger)
    assert reader.complete("q").text == "ok"
    row = {"role": "reader", "model": MODEL, "input_tokens": 4000, "output_tokens": 0}
    assert ledger.rows() == [row | {"cached": False}]
    with pytest.raises(cache.BudgetExceededError):
        reader.complete("q")


def test_model_without_price_is_refused(tmp_path):
    ledger = cache.Ledger(tmp_path / "ledger", "models", PRICES, 12.0)
    with pytest.raises(ValueError, match="no price for gpt-x"):
        ledger.record("judge", "gpt-x", (1, 1), cached=False)
    with pytest.raises(ValueError, match="no price for gpt-x"):
        cache.MeteredModel(None, "gpt-x", "judge", ledger)


def test_proxy_refuses_a_model_without_price_before_calling_upstream(tmp_path, upstream):
    base_url, _, calls = upstream
    status, body = new_proxy(tmp_path, base_url).answer(request(model="gpt-x"))
    assert status == HTTPStatus.BAD_REQUEST
    assert "no price for gpt-x" in body["error"]["message"]
    assert calls == []


@pytest.mark.parametrize(
    "reply",
    [
        completion(finish_reason="length"),
        completion(finish_reason="content_filter"),
        {**completion(), "choices": []},
        {
            **completion(),
            "choices": [{"message": {"content": "", "refusal": "no"}, "finish_reason": "stop"}],
        },
        completion(text='{"facts": ['),
        completion(text='{"facts": [{"subject": "user"}]}'),
        completion(text='{"facts": [], "notes": ""}'),
    ],
)
def test_answer_mnemo_rejects_is_paid_and_not_cached(tmp_path, upstream, reply):
    base_url, replies, calls = upstream
    replies.append((200, json.dumps(reply).encode()))
    proxy = new_proxy(tmp_path, base_url)
    assert proxy.answer(request()) == (HTTPStatus.OK, reply)
    assert proxy.answer(request()) == (HTTPStatus.OK, completion())
    assert calls == [request(), request()]
    assert [r["cached"] for r in proxy.ledger.rows()] == [False, False]


def test_ledger_leaves_out_a_line_still_being_written(tmp_path):
    ledger = cache.Ledger(tmp_path, "models", PRICES, 12.0)
    ledger.record("reader", MODEL, (10, 1), cached=False)
    with (tmp_path / "extraction.jsonl").open("w", encoding="utf-8", newline="\n") as f:
        f.write('{"role": "extraction", "mod')
    assert [r["role"] for r in ledger.rows()] == ["reader"]


def test_upstream_must_be_an_http_url():
    with pytest.raises(ValueError, match="http or https"):
        cache.open_upstream("MNEMO_LLM", 0.0, env={"MNEMO_LLM_BASE_URL": "file:///x"})


def test_per_minute_quota_is_retried_after_a_wait(tmp_path, upstream):
    base_url, replies, calls = upstream
    replies.append((429, b'[{"error": {"status": "RESOURCE_EXHAUSTED"}}]'))
    sleeps = []
    status, _ = new_proxy(tmp_path, base_url, sleeps=sleeps).answer(request())
    assert status == HTTPStatus.OK
    assert calls == [request(), request()]
    assert cache.BACKOFF_S[0] in sleeps


def test_daily_quota_spent_after_every_retry_stops_forwarding(tmp_path, upstream):
    base_url, replies, calls = upstream
    attempts = len(cache.BACKOFF_S) + 1
    replies.extend([(429, DAILY_429)] * attempts)
    proxy = new_proxy(tmp_path, base_url)
    status, body = proxy.answer(request(user="a"))
    assert status == HTTPStatus.TOO_MANY_REQUESTS
    assert "PerDay" in body["error"]["message"]
    assert proxy.answer(request(user="b"))[0] == HTTPStatus.TOO_MANY_REQUESTS
    assert len(calls) == attempts
    assert proxy.ledger.rows() == []


def test_daily_quota_that_clears_on_retry_does_not_stop(tmp_path, upstream):
    base_url, replies, calls = upstream
    replies.append((429, DAILY_429))
    proxy = new_proxy(tmp_path, base_url)
    assert proxy.answer(request(user="a"))[0] == HTTPStatus.OK
    assert proxy.daily_quota is None
    assert calls == [request(user="a"), request(user="a")]


def test_upstream_error_body_is_not_passed_on(tmp_path, upstream):
    base_url, replies, _ = upstream
    replies.append((400, b'{"error": {"message": "echo of the session content"}}'))
    status, body = new_proxy(tmp_path, base_url).answer(request())
    assert status == HTTPStatus.BAD_REQUEST
    assert "session content" not in json.dumps(body)


def test_ingestion_cost_per_session(tmp_path):
    store = cache.ExtractionCache(tmp_path)
    store.put("a" * 64, completion(prompt_tokens=3000, total_tokens=3500))
    store.put("b" * 64, completion(prompt_tokens=1000, total_tokens=1500))
    cost = cache.ingestion_cost(store, PRICES, sessions=2)
    total = (4000 * 0.25 + 1000 * 1.50) / 1e6
    assert cost == {
        "sessions": 2,
        "extraction_requests": 2,
        "input_tokens": 4000,
        "output_tokens": 1000,
        "cost_usd_total": pytest.approx(total),
        "cost_usd_per_session": pytest.approx(total / 2),
    }


def m1_summary(questions=60, m=0.5, b2=0.4):
    arms = {name: {"questions": questions, "accuracy": 0.3} for name in cli.M1_ARMS}
    arms["M"]["accuracy"], arms["B2"]["accuracy"] = m, b2
    return {
        "arms": arms,
        "ingestion": {"cost_usd_per_session": 0.0021, "sessions": 2900},
        "spent_usd": {"total": 7.5, "budget": 12.0},
    }


def write_summary(tmp_path, summary):
    path = tmp_path / "summary.json"
    path.write_text(json.dumps(summary), encoding="utf-8")
    return str(path)


def test_check_m1_prints_difference_and_cost(tmp_path, capsys):
    assert cli.main(["check-m1", write_summary(tmp_path, m1_summary())]) == 0
    out = capsys.readouterr().out
    assert "M - B2: +10.0 points" in out
    assert "USD 0.002100 per session" in out


@pytest.mark.parametrize(
    ("change", "problem"),
    [
        (lambda s: s["arms"].pop("B1"), "arm B1 is missing"),
        (lambda s: s["arms"]["M"].update(questions=59), "arm M has 59 questions"),
        (lambda s: s.pop("ingestion"), "cost per session is missing"),
        (lambda s: s.pop("spent_usd"), "total spent is missing"),
    ],
)
def test_check_m1_fails_on_incomplete_summary(tmp_path, capsys, change, problem):
    summary = m1_summary()
    change(summary)
    assert cli.main(["check-m1", write_summary(tmp_path, summary)]) == 1
    assert problem in capsys.readouterr().err


def test_summarize_m1_writes_what_check_m1_accepts(tmp_path, monkeypatch):
    class Mnemo:
        def remember(self, subject, session_id, messages, wait=True):
            return {"episode_ids": []}

        def recall(self, subject, query, **params):
            return {"facts": [], "episodes": []}

    memories = dict(zip(cli.M1_ARMS, ("none", "history", "recall", "recall"), strict=True))
    protocol = tmp_path / "config" / "m1.yaml"
    protocol.parent.mkdir()
    cfg = {"dataset": str(Path(__file__).resolve().parents[1] / "fixtures" / "toy.json")}
    cfg |= {"reader": "fake", "judge": "fake", "splits": {"dev": ["toy-dog", "toy-city"]}}
    prices = {"fake": {"input": 1.0, "output": 2.0}} | PRICES.table
    cfg |= {"prices": {"usd_per_million_tokens": prices}}
    cfg["arms"] = {name: {"memory": memory} for name, memory in memories.items()}
    protocol.write_text(json.dumps(cfg), encoding="utf-8")  # JSON is YAML
    cache.ExtractionCache(tmp_path / "m1" / "extraction").put("a" * 64, completion())
    monkeypatch.setattr(cli, "MnemoClient", lambda base_url: Mnemo())
    monkeypatch.setattr(cli, "M1_QUESTIONS", 2)
    common = ["--protocol", str(protocol), "--split", "dev", "--cache", str(tmp_path / "m1")]
    assert cli.main(["run", "--arms", "all", *common]) == 0
    out = tmp_path / "summary.json"
    assert cli.main(["summarize-m1", *common, "--out", str(out)]) == 0
    assert cli.main(["check-m1", str(out)]) == 0
    summary = json.loads(out.read_text(encoding="utf-8"))
    assert summary["ingestion"]["sessions"] == TOY_SESSIONS
    paid = {"paid": len(cli.M1_ARMS) * cli.M1_QUESTIONS, "cached": 0}
    assert summary["calls"] == {"reader": paid, "judge": paid}


def test_budget_counts_the_ledger_of_every_process(tmp_path):
    extraction = cache.Ledger(tmp_path, "extraction", PRICES, budget_usd=0.001)
    models = cache.Ledger(tmp_path, "models", PRICES, budget_usd=0.001)
    extraction.record("extraction", MODEL, (4000, 0), cached=False)
    assert models.spent() == {"extraction": pytest.approx(0.001), "total": pytest.approx(0.001)}
    with pytest.raises(cache.BudgetExceededError):
        models.check()


def test_upstream_calls_keep_the_pace(tmp_path, upstream):
    base_url, _, _ = upstream
    sleeps = []
    proxy = new_proxy(tmp_path, base_url, sleeps=sleeps)
    proxy.upstream = cache.Upstream(base_url, "test-key", min_interval_s=4.0)
    proxy.answer(request(user="a"))
    proxy.answer(request(user="b"))
    assert sleeps == [0.0, 4.0]


def test_warm_cache_skips_failed_sessions_and_counts_them():
    class Mnemo:
        def __init__(self):
            self.sessions = []

        def remember(self, subject, session_id, messages, wait=True):
            self.sessions.append(session_id)
            if session_id == "s2":
                raise MnemoError("POST /v1/episodes?wait=true: HTTP 202")

    sessions = [
        Session(id=f"s{n}", date=f"2023/05/2{n} (Sat) 10:00", messages=[msg], evidence_turns=[])
        for n, msg in enumerate([{"role": "user", "content": "hi"}] * 3, start=1)
    ]
    when = "2023/05/30 (Tue) 10:00"
    question = Question("q1", "single-session-user", "?", "", when, sessions, [], False)
    mnemo = Mnemo()
    client = cli.TolerantClient(mnemo)
    cli.warm([question], client, workers=1)
    assert mnemo.sessions == ["s1", "s2", "s3"]
    assert (client.ok, client.failed) == (2, 1)


def test_remember_with_wait_fails_when_the_extraction_did_not_end():
    class Mnemo(BaseHTTPRequestHandler):
        def do_POST(self):
            self.rfile.read(int(self.headers["Content-Length"]))
            body = b'{"episode_ids": ["e1"]}'
            self.send_response(HTTPStatus.ACCEPTED)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, format, *args):
            pass

    server = ThreadingHTTPServer(("127.0.0.1", 0), Mnemo)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    try:
        client = MnemoClient(f"http://127.0.0.1:{server.server_address[1]}")
        assert client.remember("u", "s1", [], wait=False) == {"episode_ids": ["e1"]}
        with pytest.raises(MnemoError, match="HTTP 202: the extraction did not end"):
            client.remember("u", "s1", [], wait=True)
    finally:
        server.shutdown()
        server.server_close()
