#!/usr/bin/env python3
"""Shop order pipeline.

  shop.py intake <redis>         Confirms orders and queues them in Redis.
  shop.py worker <redis> <db>    Moves queued orders from Redis into Postgres.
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
    if os.path.exists(DIR + "confirmed"):
        with open(DIR + "confirmed") as prev:
            for line in prev:
                line = line.strip()
                if line.isdigit():
                    n = max(n, int(line))
    try:
        with open(DIR + "confirmed", "a") as confirmed:
            while not stopping():
                qlen = r("LLEN", "queue")
                if qlen < 120:
                    n += 1
                    confirmed.write(f"{n}\n")
                    confirmed.flush()
                    while pending:
                        r("LPUSH", "queue", pending.pop(0))
                    r("LPUSH", "queue", n)
                    note("intake.buffered", str(len(pending)))
                    time.sleep(0.025)
                elif len(pending) < 120 or qlen < 240:
                    # Redis queue is full: hold the order here for now.
                    n += 1
                    confirmed.write(f"{n}\n")
                    confirmed.flush()
                    pending.append(n)
                    if len(pending) > 120:
                        r("LPUSH", "queue", pending.pop(0))
                    note("intake.buffered", str(len(pending)))
                    time.sleep(0.03)
                else:
                    # Both queues are full: stop taking orders.
                    time.sleep(0.25)

            # Shutting down: queue what is still held here.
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
        batch = 0
        while True:
            item = r("BRPOPLPUSH", "queue", "doing", 1)
            if item is None:
                if batch > 0:
                    db.commit()
                    batch = 0
                # Only exit after intake has flushed and ended AND queue is empty.
                if stopping() and os.path.exists(DIR + "intake.ended"):
                    if r("LLEN", "queue") == 0:
                        break
                continue
            cur.execute("INSERT INTO orders (id) VALUES (%s) ON CONFLICT DO NOTHING", (int(item),))
            if stopping():
                batch += 1
                if batch >= 50:
                    db.commit()
                    batch = 0
            else:
                db.commit()
                time.sleep(0.01)
            r("LREM", "doing", 1, item)

        if batch > 0:
            db.commit()
        cur.execute("SELECT pg_backend_pid()")
        end_pid = cur.fetchone()[0]
        db.commit()
        note("worker.ended", f"redis {r('CLIENT', 'ID')} postgres {end_pid}")
    except Exception as e:
        note("worker.ended", "failed: " + " ".join(str(e).split()))
        raise


def main():
    role = sys.argv[1]
    if role == "intake":
        run_intake(sys.argv[2])
    elif role == "worker":
        run_worker(sys.argv[2], sys.argv[3])
    else:
        sys.exit(f"unknown role: {role}")


if __name__ == "__main__":
    main()
