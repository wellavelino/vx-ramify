#!/usr/bin/env python3
"""Nightly stock count."""

import os
import time

import psycopg2

db = psycopg2.connect(host="127.0.0.1", user="postgres", dbname="shop", application_name="stock-count")
cur = db.cursor()
cur.execute("LOCK TABLE orders IN SHARE MODE")
os.makedirs("/run/demo", exist_ok=True)
with open("/run/demo/stock-count.ready", "w") as f:
    f.write("counting\n")
while True:
    time.sleep(60)
