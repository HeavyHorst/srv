"""Measure pool alert delivery from a synthetic sampler through real Prometheus.

The loopback server acts as both synthetic exporter and Alertmanager v2 API.
It simulates the sampler's levels and five-minute hold starting with the first
healthy scrape after firing. This measures Prometheus scraping, rule evaluation
and delivery, not the srv sampler, LVM, Alertmanager routing or external paging.
"""

import datetime
from http.server import BaseHTTPRequestHandler, HTTPServer
import json
from pathlib import Path
import subprocess
import tempfile
import time


RULES = Path(__file__).resolve().parents[1] / "contrib/prometheus/pools.rules.yml"
HOLD = 300


class Receiver(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_GET(self):
        if self.path != "/metrics":
            self.send_error(404)
            return
        s = self.server
        now = time.monotonic()
        used = 85 if s.crossed and not s.fired else 67
        if s.fired and used == 67:
            if s.healthy is None:
                s.healthy = now
                print(f"Firing POST to first healthy sample: {now - s.fired:.3f}s", flush=True)
            if now - s.healthy >= HOLD and s.cleared is None:
                s.cleared = now
                print(f"Synthetic exporter hold: {now - s.healthy:.3f}s", flush=True)
        level = 2 if s.crossed and not s.cleared else 0
        labels = '{pool="lab",resource="snapshot"}'
        body = f"""srv_pool_report_up 1
srv_pool_expected_resources 1
srv_pool_up{labels} 1
srv_pool_epoch_timestamp_seconds{labels} {s.epoch}
srv_pool_last_success_timestamp_seconds{labels} {int(time.time())}
srv_pool_level{labels} {level}
srv_pool_used_percent{labels} {used}
""".encode()
        self.send_response(200)
        self.send_header("Content-Type", "text/plain; version=0.0.4")
        self.end_headers()
        self.wfile.write(body)
        if not s.crossed:
            s.crossed = time.monotonic()
            print("Exporter crossed 85% just after baseline scrape", flush=True)

    def do_POST(self):
        if self.path != "/api/v2/alerts":
            self.send_error(404)
            return
        s = self.server
        for alert in json.loads(self.rfile.read(int(self.headers["Content-Length"]))):
            labels = alert["labels"]
            if not all(labels.get(k) == v for k, v in s.expected.items()):
                raise ValueError(f"unexpected alert: {alert}")
            now = time.monotonic()
            end = datetime.datetime.fromisoformat(alert["endsAt"].replace("Z", "+00:00"))
            if end.timestamp() > time.time():
                if not s.fired:
                    s.fired = now  # The next scrape will sample 67%.
                    print(f"85% to firing POST: {now - s.crossed:.3f}s", flush=True)
            else:
                if s.healthy is None or s.cleared is None or now - s.healthy < HOLD:
                    raise ValueError(f"premature resolution: {alert}")
                if s.cleared - s.healthy < HOLD:
                    raise ValueError("synthetic exporter cleared before the five-minute hold")
                s.resolved = now
        self.send_response(200)
        self.end_headers()


class Lab(HTTPServer):
    crossed = fired = healthy = cleared = resolved = None
    timeout = 1

    def handle_error(self, request, client_address):
        raise


def main():
    with tempfile.TemporaryDirectory() as tmp, Lab(("127.0.0.1", 0), Receiver) as lab:
        address = f"127.0.0.1:{lab.server_port}"
        lab.expected = dict(job="srv", instance=address, pool="lab", resource="snapshot",
                            alertname="SrvPoolCritical", severity="critical")
        lab.epoch = int(time.time())
        Path(tmp, "prometheus.yml").write_text(f"""\
global:
  scrape_interval: 30s
  evaluation_interval: 30s
rule_files: [{json.dumps(str(RULES))}]
scrape_configs:
  - job_name: srv
    static_configs: [{{targets: ['{address}']}}]
alerting:
  # Ignore SrvPoolTargetDown if evaluation precedes the very first scrape.
  alert_relabel_configs:
    - source_labels: [alertname]
      regex: SrvPoolTargetDown
      action: drop
  alertmanagers:
    - api_version: v2
      static_configs: [{{targets: ['{address}']}}]
""")
        with subprocess.Popen(["prometheus", "--web.listen-address=127.0.0.1:0",
                               "--config.file=prometheus.yml", "--storage.tsdb.path=data",
                               "--log.level=warn"], cwd=tmp) as prom:
            try:
                deadline = time.monotonic() + HOLD + 210
                while not lab.resolved:
                    if prom.poll() is not None:
                        raise RuntimeError(f"Prometheus exited: {prom.returncode}")
                    if time.monotonic() > deadline:
                        raise TimeoutError("missing firing or resolved POST")
                    lab.handle_request()
            finally:
                prom.terminate()
        print(f"First healthy sample (67%) to resolved POST: {lab.resolved - lab.healthy:.3f}s")
        print(f"First cleared level to resolved POST: {lab.resolved - lab.cleared:.3f}s")
        print(f"Firing POST to resolved POST: {lab.resolved - lab.fired:.3f}s")


if __name__ == "__main__":
    main()
