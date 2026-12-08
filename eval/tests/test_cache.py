import json
import threading
from http import HTTPStatus
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

import pytest
from chat_payloads import MODEL, PRICES, completion, request

from mnemo_eval import cache, cli
from mnemo_eval.client import MnemoClient, MnemoError
from mnemo_eval.datasets.longmemeval import Question, Session
from mnemo_eval.models import Completion

TOY_SESSIONS = 3  # the sessions of fixtures/toy.json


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


def test_ledger_leaves_out_a_line_still_being_written(tmp_path):
    ledger = cache.Ledger(tmp_path, "models", PRICES, 12.0)
    ledger.record("reader", MODEL, (10, 1), cached=False)
    with (tmp_path / "extraction.jsonl").open("w", encoding="utf-8", newline="\n") as f:
        f.write('{"role": "extraction", "mod')
    assert [r["role"] for r in ledger.rows()] == ["reader"]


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


def test_calls_in_flight_count_against_the_budget(tmp_path):
    ledger = cache.Ledger(tmp_path, "extraction", PRICES, budget_usd=0.001)
    with ledger.reserve(0.0006), pytest.raises(cache.BudgetExceededError), ledger.reserve(0.0006):
        pass
    with ledger.reserve(0.0006):  # released when the first call ended
        ledger.record("extraction", MODEL, (2000, 0), cached=False)
    with pytest.raises(cache.BudgetExceededError), ledger.reserve(0.0006):
        pass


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
