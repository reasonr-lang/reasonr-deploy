# Presidio's analyzer as a Linux service (compiler plan 0054): the REST
# API of its image — POST /analyze, GET /health — over the pip package,
# with the NLP models the environment installs.
import json
import os
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

from presidio_analyzer import AnalyzerEngine
from presidio_analyzer.nlp_engine import NlpEngineProvider

LANGS = os.environ.get("PRESIDIO_LANGUAGES", "en").split(",")
MODELS = {"en": "en_core_web_lg", "de": "de_core_news_lg", "es": "es_core_news_lg", "fr": "fr_core_news_lg"}
provider = NlpEngineProvider(nlp_configuration={"nlp_engine_name": "spacy", "models": [{"lang_code": l, "model_name": MODELS[l]} for l in LANGS]})
engine = AnalyzerEngine(nlp_engine=provider.create_engine(), supported_languages=LANGS)


class Handler(BaseHTTPRequestHandler):
    def _send(self, code, body):
        data = json.dumps(body).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        if self.path == "/health":
            self._send(200, "Presidio Analyzer service is up")
        else:
            self._send(404, {"error": "not found"})

    def do_POST(self):
        if self.path != "/analyze":
            return self._send(404, {"error": "not found"})
        req = json.loads(self.rfile.read(int(self.headers.get("Content-Length", 0))) or b"{}")
        try:
            found = engine.analyze(text=req["text"], language=req.get("language", "en"), entities=req.get("entities"),
                                   score_threshold=req.get("score_threshold"))
        except Exception as e:  # a language or an entity the engine lacks
            return self._send(400, {"error": str(e)})
        self._send(200, [{"entity_type": f.entity_type, "start": f.start, "end": f.end, "score": f.score} for f in found])

    def log_message(self, *args):
        pass


ThreadingHTTPServer(("0.0.0.0", int(os.environ.get("PORT", "3000"))), Handler).serve_forever()
