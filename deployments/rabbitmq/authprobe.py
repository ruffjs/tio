#!/usr/bin/env python3
"""Dump RabbitMQ HTTP auth backend requests. Allow everything for probing."""
from http.server import BaseHTTPRequestHandler, HTTPServer
import json, sys


class H(BaseHTTPRequestHandler):
    def do_POST(self):
        n = int(self.headers.get("content-length", 0))
        body = self.rfile.read(n).decode()
        rec = {"path": self.path, "content_type": self.headers.get("content-type"),
               "body": body}
        if "?" in self.path:
            rec["query"] = self.path.split("?", 1)[1]
        print(json.dumps(rec, ensure_ascii=False), flush=True)
        self.send_response(200)
        self.send_header("content-type", "text/plain")
        self.end_headers()
        self.wfile.write(b"allow")

    def do_GET(self):
        self.do_POST()

    def log_message(self, *a):
        pass


HTTPServer(("0.0.0.0", 18080), H).serve_forever()
