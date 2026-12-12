#!/usr/bin/env python3
"""Seed the Homelab Mapper database with demo hosts and containers.

The database schema is owned by the server: this script never creates or drops
tables. Run the server once first so it creates the database and applies its
migrations, then run this script.

WARNING: seeding deletes all existing hosts and containers, so it refuses to run
without --force. It is meant for development only.

Usage:
    python3 scripts/seed_test_data.py --force [DB_PATH]

DB_PATH defaults to server/data.db relative to the repository root.
"""

import argparse
import hashlib
import os
import random
import sqlite3
import sys
from datetime import datetime, timedelta, timezone

SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
REPO_ROOT = os.path.dirname(SCRIPT_DIR)
DEFAULT_DB_PATH = os.path.join(REPO_ROOT, "server", "data.db")

# Columns the server's migrations add to the hosts table. Seeding an older
# database would fail without them, so check for them up front.
REQUIRED_HOST_COLUMNS = {
    "cert_fingerprint",
    "pending_fingerprint",
    "hostname",
    "os",
    "platform",
}
REQUIRED_CONTAINER_COLUMNS = {"memory_usage", "cpu_usage"}


def fake_fingerprint(seed):
    """Return a deterministic, fake 32-byte uppercase colon-separated hex value."""
    digest = hashlib.sha256(seed.encode("utf-8")).hexdigest().upper()
    return ":".join(digest[i : i + 2] for i in range(0, len(digest), 2))


def fail(message):
    print(f"error: {message}", file=sys.stderr)
    sys.exit(1)


def check_schema(conn, db_path):
    tables = {
        row[0]
        for row in conn.execute("SELECT name FROM sqlite_master WHERE type = 'table'")
    }
    missing_tables = {"hosts", "containers"} - tables
    if missing_tables:
        fail(
            f"{db_path} exists but is missing table(s): {', '.join(sorted(missing_tables))}. "
            "Start the server once so it creates the database and runs migrations."
        )

    host_columns = {row[1] for row in conn.execute("PRAGMA table_info(hosts)")}
    missing_host_columns = REQUIRED_HOST_COLUMNS - host_columns
    if missing_host_columns:
        fail(
            f"{db_path} has an outdated schema (hosts is missing "
            f"{', '.join(sorted(missing_host_columns))}). "
            "Run the current server once so it applies its migrations, then retry."
        )

    container_columns = {row[1] for row in conn.execute("PRAGMA table_info(containers)")}
    missing_container_columns = REQUIRED_CONTAINER_COLUMNS - container_columns
    if missing_container_columns:
        fail(
            f"{db_path} has an outdated schema (containers is missing "
            f"{', '.join(sorted(missing_container_columns))}). "
            "Run the current server once so it applies its migrations, then retry."
        )


def seed_data(db_path):
    if not os.path.isfile(db_path):
        fail(
            f"database not found at {db_path}. "
            "Start the server once so it creates the database and runs migrations, then retry."
        )

    print(f"Connecting to database at: {db_path}")
    conn = sqlite3.connect(db_path, timeout=10)
    # Manage transactions explicitly instead of relying on implicit BEGIN.
    conn.isolation_level = None
    try:
        conn.execute("PRAGMA busy_timeout=5000")
        check_schema(conn, db_path)

        now = datetime.now(timezone.utc)
        now_iso = now.strftime("%Y-%m-%dT%H:%M:%SZ")

        # name, url, status, fingerprint-seed (None = not yet pinned),
        # hostname, os, platform
        hosts_to_add = [
            (
                "Raspberry Pi 4",
                "https://192.0.2.10:8443",
                "online",
                "raspberry-pi-4",
                "rpi4",
                "linux",
                "debian",
            ),
            (
                "Main Server",
                "https://192.0.2.11:8443",
                "online",
                "main-server",
                "homeserver",
                "linux",
                "ubuntu",
            ),
            (
                "Storage NAS",
                "https://192.0.2.12:8443",
                "cert_mismatch",
                "storage-nas",
                "nas",
                "linux",
                "debian",
            ),
            (
                "Backup VPS",
                "https://192.0.2.13:8443",
                "unauthorized",
                "backup-vps",
                "backup-vps",
                "linux",
                "debian",
            ),
            (
                "New Node",
                "https://192.0.2.14:8443",
                "offline",
                None,
                "new-node",
                "linux",
                "debian",
            ),
        ]

        image_pool = [
            ("jellyfin/jellyfin", "Jellyfin", "8096, 8920"),
            ("homeassistant/home-assistant", "Home Assistant", "8123"),
            ("linuxserver/plex", "Plex", "32400"),
            ("pihole/pihole", "Pi-hole", "53, 80"),
            ("containrrr/watchtower", "Watchtower", "None"),
            ("nginx:latest", "Nginx Proxy", "80, 443"),
            ("portainer/portainer-ce", "Portainer", "9000, 9443"),
            ("postgres:15-alpine", "PostgreSQL", "5432"),
            ("redis:alpine", "Redis", "6379"),
            ("linuxserver/deluge", "Deluge", "8112, 58846"),
            ("grafana/grafana", "Grafana", "3000"),
            ("prom/prometheus", "Prometheus", "9090"),
        ]

        conn.execute("BEGIN IMMEDIATE")
        try:
            # Children first, then their parents. The schema stays untouched.
            conn.execute("DELETE FROM containers")
            conn.execute("DELETE FROM hosts")

            for (
                name,
                url,
                status,
                fingerprint_seed,
                hostname,
                os_name,
                platform,
            ) in hosts_to_add:
                if status == "online":
                    last_seen = now_iso
                elif status == "offline":
                    last_seen = (now - timedelta(hours=6)).strftime(
                        "%Y-%m-%dT%H:%M:%SZ"
                    )
                else:
                    last_seen = now_iso

                token = "dummy-token-" + name.lower().replace(" ", "-")
                fingerprint = (
                    fake_fingerprint(fingerprint_seed) if fingerprint_seed else ""
                )
                # A host in cert_mismatch presents a new certificate that is
                # waiting for the user to trust it.
                pending_fingerprint = (
                    fake_fingerprint(fingerprint_seed + "-pending")
                    if status == "cert_mismatch"
                    else ""
                )

                cpu_cores = random.choice([2, 4, 8, 16])
                mem_total = random.choice([8, 16, 32, 64]) * 1024 * 1024 * 1024
                mem_used = int(mem_total * random.uniform(0.1, 0.8))
                disk_total = random.choice([128, 256, 512, 1024]) * 1024 * 1024 * 1024
                disk_used = int(disk_total * random.uniform(0.1, 0.7))

                cursor = conn.execute(
                    """
                    INSERT INTO hosts (
                        name, url, token, status, last_seen, cpu_usage, cpu_cores,
                        mem_total, mem_used, mem_percent, disk_total, disk_used,
                        uptime, cert_fingerprint, pending_fingerprint, hostname,
                        os, platform
                    )
                    VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
                    """,
                    (
                        name,
                        url,
                        token,
                        status,
                        last_seen,
                        random.uniform(2, 45),
                        cpu_cores,
                        mem_total,
                        mem_used,
                        (mem_used / mem_total) * 100,
                        disk_total,
                        disk_used,
                        random.randint(3600, 1000000)
                        if status == "online"
                        else 0,
                        fingerprint,
                        pending_fingerprint,
                        hostname,
                        os_name,
                        platform,
                    ),
                )
                host_id = cursor.lastrowid

                if status != "online":
                    continue

                num_containers = random.randint(3, 8)
                for img, app_name, ports in random.sample(image_pool, num_containers):
                    state = "running" if random.random() > 0.1 else "exited"
                    container_id = os.urandom(8).hex()
                    c_mem = (
                        random.randint(50, 800) * 1024 * 1024
                        if state == "running"
                        else 0
                    )
                    c_cpu = random.uniform(0.1, 5.0) if state == "running" else 0

                    conn.execute(
                        """
                        INSERT INTO containers (
                            host_id, container_id, names, image, state,
                            status_str, ports, memory_usage, cpu_usage
                        )
                        VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
                        """,
                        (
                            host_id,
                            container_id,
                            "/" + app_name.lower().replace(" ", "-"),
                            img,
                            state,
                            "Up 2 days" if state == "running" else "Exited (0) 5 hours ago",
                            ports,
                            c_mem,
                            c_cpu,
                        ),
                    )

            conn.execute("COMMIT")
        except Exception:
            conn.execute("ROLLBACK")
            raise
    finally:
        conn.close()

    print("Demo data seeded successfully! Refresh your browser to see the new layout.")


def main():
    parser = argparse.ArgumentParser(
        description="Seed an existing Homelab Mapper database with demo data. "
        "This deletes all hosts and containers in the database.",
    )
    parser.add_argument(
        "--force",
        action="store_true",
        help="required: confirm that existing hosts and containers will be replaced",
    )
    parser.add_argument(
        "db_path",
        nargs="?",
        default=DEFAULT_DB_PATH,
        help=f"path to the SQLite database (default: {DEFAULT_DB_PATH})",
    )
    args = parser.parse_args()

    if not args.force:
        fail(
            "refusing to seed without --force: this wipes all hosts and containers. "
            "Usage: python3 scripts/seed_test_data.py --force [DB_PATH]"
        )

    seed_data(os.path.abspath(args.db_path))


if __name__ == "__main__":
    main()
