#!/usr/bin/env python3
"""Live multi-VM order pipeline for the vx-ramify demo.

Three roles run across three plain Virtax VMs (app, redis, db):
  demo-app.py intake <redis>          Confirms orders, buffers in RAM when Redis backs up, pushes to Redis over ONE persistent TCP socket.
  demo-app.py worker <redis> <db>     Drains Redis -> Postgres over ONE persistent Redis socket and ONE persistent Postgres socket.
  demo-app.py stock-count <db>        Simulates the production fault: holds LOCK TABLE orders IN SHARE MODE indefinitely.

Why every naive restart loses data or breaks the pipeline:
  - Restarting `app` loses confirmed orders sitting in intake's RAM buffer.
  - Restarting `redis` loses confirmed orders sitting in Redis RAM (--save "" --appendonly no).
  - Restarting `db` breaks worker's persistent Postgres TCP connection, leaving queued orders stranded.
  - Only terminating the blocking `stock-count` Postgres backend keeps RAM, Redis, AND live TCP sockets intact -> 0 orders lost.
"""

import os
import socket
import sys
import time

DIR = "/run/demo/"


class Redis:
    def __init__(self, host, port=6379):
        self.sock = socket.create_connection((host, port), timeout=10)
        self.sock.settimeout(None)
        self.replies = self.sock.makefile("rb")

    def __call__(self, *words):
        out = b"*%d\r\n" % len(words)
        for w in words:
            b = str(w).encode()
            out += b"$%d\r\n%s\r\n" % (len(b), b)
        self.sock.sendall(out)
        line = self.replies.readline()
        if not line.endswith(b"\r\n") or line[:1] == b"-":
            raise ConnectionError(f"redis error: {line!r}")
        kind, value = line[:1], line[1:-2]
        if kind in b"$*":
            if int(value) < 0:
                return None
            return self.replies.read(int(value) + 2)[:-2].decode()
        return int(value)


def note(name, text):
    os.makedirs(DIR, exist_ok=True)
    tmp = f"{DIR}.{name}.{os.getpid()}.tmp"
    with open(tmp, "w") as f:
        f.write(text + "\n")
    os.replace(tmp, DIR + name)


def stopping():
    return os.path.exists(DIR + "stop")


def run_intake(redis_host):
    r = Redis(redis_host)
    cid = r("CLIENT", "ID")
    note("intake.started", f"redis {cid}")
    pending = []
    n = 0
    try:
        with open(DIR + "confirmed", "w") as confirmed:
            while not stopping():
                n += 1
                confirmed.write(f"{n}\n")
                confirmed.flush()
                qlen = r("LLEN", "queue")
                if qlen < 120:
                    # Normal flow: flush any buffered RAM orders first, then push n.
                    while pending:
                        r("LPUSH", "queue", pending.pop(0))
                    r("LPUSH", "queue", n)
                    note("intake.buffered", str(len(pending)))
                    time.sleep(0.025)
                else:
                    # Backpressure (DB locked & Redis queue full): hold confirmed orders in app RAM!
                    pending.append(n)
                    # Keep pushing slowly to Redis too so both Redis RAM and app RAM grow.
                    if len(pending) > 120:
                        r("LPUSH", "queue", pending.pop(0))
                    note("intake.buffered", str(len(pending)))
                    time.sleep(0.03 if len(pending) < 250 else 0.1)

            # Graceful shutdown: flush all in-memory confirmed orders to Redis before exiting.
            while pending:
                r("LPUSH", "queue", pending.pop(0))
            note("intake.buffered", "0")
        note("intake.ended", f"redis {r('CLIENT', 'ID')}")
    except Exception as e:
        note("intake.ended", "failed: " + " ".join(str(e).split()))
        raise


def run_worker(redis_host, db_host):
    import psycopg2

    r = Redis(redis_host)
    db = psycopg2.connect(host=db_host, user="postgres", dbname="shop", application_name="shop-worker")
    cur = db.cursor()
    cur.execute("SELECT pg_backend_pid()")
    pid = cur.fetchone()[0]
    db.commit()
    note("worker.started", f"redis {r('CLIENT', 'ID')} postgres {pid}")

    try:
        while True:
            item = r("BRPOPLPUSH", "queue", "doing", 1)
            if item is None:
                # Only exit after intake has flushed and ended AND queue is empty.
                if stopping() and os.path.exists(DIR + "intake.ended"):
                    if r("LLEN", "queue") == 0:
                        break
                continue
            cur.execute("INSERT INTO orders (id) VALUES (%s) ON CONFLICT DO NOTHING", (int(item),))
            db.commit()
            r("LREM", "doing", 1, item)
            if not stopping():
                time.sleep(0.01)

        cur.execute("SELECT pg_backend_pid()")
        end_pid = cur.fetchone()[0]
        db.commit()
        note("worker.ended", f"redis {r('CLIENT', 'ID')} postgres {end_pid}")
    except Exception as e:
        note("worker.ended", "failed: " + " ".join(str(e).split()))
        raise


def run_stock_count(db_host):
    import psycopg2

    db = psycopg2.connect(host=db_host, user="postgres", dbname="shop", application_name="stock-count")
    cur = db.cursor()
    cur.execute("BEGIN")
    cur.execute("LOCK TABLE orders IN SHARE MODE")
    note("stock-count.ready", "locked")
    while True:
        time.sleep(60)


def main():
    role = sys.argv[1]
    if role == "intake":
        run_intake(sys.argv[2])
    elif role == "worker":
        run_worker(sys.argv[2], sys.argv[3])
    elif role == "stock-count":
        run_stock_count(sys.argv[2])
    else:
        sys.exit(f"unknown role: {role}")


if __name__ == "__main__":
    main()
