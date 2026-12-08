import json
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import pytest

from mnemo_eval.client import API_KEY_ENV, MnemoClient, MnemoError


class RecordingHandler(BaseHTTPRequestHandler):
    """Answers every POST with an empty recall and records its Authorization."""

    def do_POST(self):
        self.rfile.read(int(self.headers["Content-Length"]))
        self.server.authorizations.append(self.headers.get("Authorization"))
        body = json.dumps({"facts": [], "episodes": []}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, format, *args):
        pass


class CutHandler(BaseHTTPRequestHandler):
    """Cuts the connection after the status line or without answering at all."""

    def do_POST(self):
        self.rfile.read(int(self.headers["Content-Length"]))
        if self.server.mode == "truncated":
            self.send_response(200)
            self.send_header("Content-Length", "100")
            self.end_headers()
            self.wfile.write(b'{"facts"')
        self.close_connection = True

    def log_message(self, format, *args):
        pass


@pytest.fixture
def serve():
    servers = []

    def start(handler, **attrs):
        server = ThreadingHTTPServer(("127.0.0.1", 0), handler)
        for name, value in attrs.items():
            setattr(server, name, value)
        thread = threading.Thread(target=server.serve_forever)
        thread.start()
        servers.append((server, thread))
        return server

    yield start
    for server, thread in servers:
        server.shutdown()
        server.server_close()
        thread.join()


def test_key_comes_from_the_environment_without_api_key(serve, monkeypatch):
    monkeypatch.setenv(API_KEY_ENV, "mnemo_from_env")
    server = serve(RecordingHandler, authorizations=[])
    MnemoClient(f"http://127.0.0.1:{server.server_port}").recall("s", "q")
    assert server.authorizations == ["Bearer mnemo_from_env"]


def test_api_key_argument_wins_over_the_environment(serve, monkeypatch):
    monkeypatch.setenv(API_KEY_ENV, "mnemo_from_env")
    server = serve(RecordingHandler, authorizations=[])
    MnemoClient(f"http://127.0.0.1:{server.server_port}", api_key="mnemo_arg").recall("s", "q")
    assert server.authorizations == ["Bearer mnemo_arg"]


@pytest.mark.parametrize("mode", ["truncated", "no answer"])
def test_connection_cut_while_reading_is_mnemo_error(serve, mode):
    server = serve(CutHandler, mode=mode)
    with pytest.raises(MnemoError, match="POST /v1/recall"):
        MnemoClient(f"http://127.0.0.1:{server.server_port}", api_key="k").recall("s", "q")
