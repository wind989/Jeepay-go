"""Exercise the running Compose stack through HTTP and a local mock merchant."""

from concurrent.futures import ThreadPoolExecutor
from hashlib import sha256
from http.client import HTTPConnection
from http.server import BaseHTTPRequestHandler, HTTPServer
import hmac
import json
import os
from pathlib import Path
import subprocess
import sys
import threading
import time
from urllib.parse import urlsplit
from uuid import uuid4


def receive_notifications():
    attempts = {}

    class Merchant(BaseHTTPRequestHandler):
        def log_message(self, *_):
            pass

        def do_POST(self):
            event = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
            event_id = event["eventId"]
            attempts[event_id] = attempts.get(event_id, 0) + 1
            retry = event["eventType"] == "PAYMENT_SUCCEEDED" and attempts[event_id] < 3
            status = 503 if retry else 204
            assert self.headers["X-Event-Id"] == event_id and self.headers["X-Signature"]
            self.send_response(status)
            self.end_headers()
            print(json.dumps({"event_id": event_id, "status": status}), flush=True)

    HTTPServer(("127.0.0.1", 9220), Merchant).serve_forever()


def docker(*args):
    return subprocess.run(["docker", *args], check=True, text=True, capture_output=True).stdout.strip()


def request(method, target, payload=None, *, token=None, app=None):
    data = b"" if payload is None else json.dumps(payload, separators=(",", ":")).encode()
    headers = {"Content-Type": "application/json"}
    if token:
        headers["Authorization"] = "Bearer " + token
    if app:
        url, stamp = urlsplit(target), str(int(time.time()))
        canonical = "\n".join(("jeepay-merchant-v1", app["appId"], stamp, method,
                               url.path, url.query, sha256(data).hexdigest()))
        headers.update({"X-App-Id": app["appId"], "X-Timestamp": stamp,
                        "X-Signature": hmac.new(app["secret"].encode(), canonical.encode(), sha256).hexdigest()})
    conn = HTTPConnection("127.0.0.1", int(os.getenv("APP_PORT", "9216")), timeout=12)
    try:
        conn.request(method, target, data, headers)
        response = conn.getresponse()
        return response.status, json.loads(response.read()), response.getheader("Retry-After")
    finally:
        conn.close()


def ok(response, status=200):
    code, result, _ = response
    assert code == status and result["code"] == "OK", (code, result.get("code"))
    return result["data"]


def concurrent(count, work):
    barrier = threading.Barrier(count, timeout=15)

    def call(index):
        barrier.wait()
        return work(index)

    with ThreadPoolExecutor(max_workers=count) as pool:
        return list(pool.map(call, range(count)))


def exercise(receiver):
    admin = os.environ["ADMIN_TOKEN"]
    channel = os.environ["MOCK_CHANNEL_TOKEN"]
    tag = uuid4().hex[:10]
    mch = "M-" + tag
    ok(request("POST", "/admin/merchants", {"mchNo": mch, "name": "Compose smoke"}, token=admin), 201)
    app_path = f"/admin/merchants/{mch}/apps"
    app = ok(request("POST", app_path, {"appId": "A-" + tag, "name": "Orders", "notify": True}, token=admin), 201)
    another = ok(request("POST", app_path, {"appId": "B-" + tag, "name": "Rate limit"}, token=admin), 201)
    body = {"mchOrderNo": "ORDER", "amount": 1000, "subject": "Smoke payment"}
    order_path = "/api/pay/unifiedOrder"
    responses = concurrent(16, lambda _: request("POST", order_path, body, app=app))
    orders = [ok(response) for response in responses]
    assert len({item["payOrderId"] for item in orders}) == 1
    order = orders[0]
    assert request("POST", order_path, body | {"amount": 2000}, app=app)[0] == 409
    paid = ok(request("POST", "/channel/mock/payment", {
        "payOrderId": order["payOrderId"], "channelOrderId": order["channelOrderId"],
        "amount": order["amount"], "currency": order["currency"],
    }, token=channel))
    assert paid["status"] == "PAID"

    def refund(index):
        return request("POST", "/api/refund/refundOrder", {
            "payOrderId": order["payOrderId"], "mchRefundNo": f"REFUND-{index}", "refundAmount": 100,
        }, app=app)

    refunds = concurrent(20, refund)
    admitted = [ok(result) for result in refunds if result[0] == 200]
    assert len(admitted) == 10 and sum(result[0] == 409 for result in refunds) == 10
    for item in admitted:
        ok(request("POST", "/channel/mock/refund", {
            "refundOrderId": item["refundOrderId"], "refundAmount": item["refundAmount"], "succeeded": True,
        }, token=channel))
    query = f'/api/pay/query?payOrderId={order["payOrderId"]}'
    refunded = ok(request("GET", query, app=app))
    assert refunded["status"] == "REFUNDED" and refunded["refundedAmount"] == 1000

    limit = int(os.getenv("APP_REQUESTS_PER_MINUTE", "60"))
    for _ in range(limit):
        assert request("GET", query, app=another)[0] == 404
    status, error, wait = request("GET", query, app=another)
    assert status == 429 and error["code"] == "RATE_LIMITED" and int(wait) > 0

    expected_event = order["payOrderId"] + "-PAYMENT_SUCCEEDED"
    deadline = time.monotonic() + 100
    while time.monotonic() < deadline:
        lines = docker("logs", receiver).splitlines()
        deliveries = [row["status"] for line in lines if line.startswith("{")
                      for row in [json.loads(line)] if row["event_id"] == expected_event]
        if len(deliveries) >= 3:
            assert deliveries == [503, 503, 204], deliveries
            break
        time.sleep(1)
    else:
        raise AssertionError("RocketMQ notification was not delivered after retries")
    print("Compose smoke passed: 16 duplicate calls, 20 concurrent refunds, Redis 429, RocketMQ [503, 503, 204].")


def main():
    if sys.argv[1:] == ["receive"]:
        receive_notifications()
        return
    container = docker("compose", "ps", "-q", "gateway")
    assert container, "Start the Compose stack before running the smoke test"
    receiver = docker("run", "-d", "--rm", "--network", f"container:{container}",
                      "--mount", f"type=bind,src={Path(__file__).resolve()},dst=/smoke.py,readonly",
                      "python:3.13-alpine", "python", "/smoke.py", "receive")
    try:
        exercise(receiver)
    finally:
        subprocess.run(["docker", "stop", "--time", "2", receiver], check=False, capture_output=True)


if __name__ == "__main__":
    main()
