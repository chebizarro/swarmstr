"""Loopback-only TLS/WebSocket peer for native client tests. Private keys are fixtures."""
import base64
import hashlib
import json
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
import ssl
import sys


class Peer(BaseHTTPRequestHandler):
    protocol_version = 'HTTP/1.1'

    def log_message(self, *args):
        pass

    def do_GET(self):
        port = self.server.server_port
        if sys.argv[1] == 'plain' or self.path == '/redirected':
            (Path(sys.argv[2]) / 'unexpected-redirect').touch()
        if self.path in ('/redirect', '/downgrade'):
            self.send_response(302)
            scheme = 'https' if self.path == '/redirect' else 'http'
            target = port if self.path == '/redirect' else int(sys.argv[3])
            path = '/redirected' if self.path == '/redirect' else '/ws'
            self.send_header('Location', f'{scheme}://127.0.0.1:{target}{path}')
            self.send_header('Content-Length', '0')
            self.end_headers()
            return
        key = self.headers.get('Sec-WebSocket-Key')
        if self.path not in ('/ws', '/redirected') or not key or self.headers.get('Upgrade', '').lower() != 'websocket':
            self.send_error(400)
            return
        accept = hashlib.sha1((key + '258EAFA5-E914-47DA-95CA-C5AB0DC85B11').encode()).digest()
        self.send_response(101)
        self.send_header('Upgrade', 'websocket')
        self.send_header('Connection', 'Upgrade')
        self.send_header('Sec-WebSocket-Accept', base64.b64encode(accept).decode())
        self.end_headers()
        self.close_connection = True
        try:
            self.frame({'type': 'event', 'event': 'connect.challenge', 'payload': {'nonce': 'fixture', 'ts': 1}})
            request = self.read_frame()
            if not request:
                return
            assert request['method'] == 'connect'
            auth = request['params']['auth']
            assert auth['bootstrapToken'] == 'fixture-code' and 'token' not in auth and 'deviceToken' not in auth
            self.frame({'type': 'res', 'id': request['id'], 'ok': True, 'payload': {
                'type': 'hello-ok', 'protocol': 4, 'server': {'connId': 'fixture', 'version': 'fixture'},
                'features': {'methods': [], 'events': []},
                'auth': {'role': 'operator', 'scopes': request['params']['scopes'], 'deviceToken': 'fixture-device-token'},
                'snapshot': {'presence': None, 'health': None, 'stateVersion': {'presence': 0, 'health': 0}, 'uptimeMs': 0},
                'policy': {'maxPayload': 1048576, 'maxBufferedBytes': 1048576, 'tickIntervalMs': 30000},
            }})
            if self.read_frame() is None:
                self.wfile.write(b'\x88\x02\x03\xe8')
        except (ConnectionError, ssl.SSLError):
            pass

    def frame(self, payload):
        buf = json.dumps(payload, separators=(',', ':')).encode()
        size = bytes([len(buf)]) if len(buf) < 126 else b'\x7e' + len(buf).to_bytes(2, 'big')
        self.wfile.write(b'\x81' + size + buf)

    def read_frame(self):
        head = self.rfile.read(2)
        if not head or head[0] != 0x81:
            return None
        size = head[1] & 127
        if size == 126:
            size = int.from_bytes(self.rfile.read(2), 'big')
        assert size < 65535 and head[1] & 128
        mask = self.rfile.read(4)
        return json.loads(bytes(b ^ mask[i % 4] for i, b in enumerate(self.rfile.read(size))))


with ThreadingHTTPServer(('127.0.0.1', 0), Peer) as server:
    if sys.argv[1] == 'tls':
        fixture = Path(sys.argv[2])
        tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
        tls.load_cert_chain(fixture / 'server.pem', fixture / 'server-key.pem')
        server.socket = tls.wrap_socket(server.socket, server_side=True)
    print(server.server_port, flush=True)
    server.serve_forever()
