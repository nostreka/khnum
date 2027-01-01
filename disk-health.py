#!/usr/bin/python3 -I
"""Answer one HTTP request with the state of the RAID arrays and drives listed in a JSON file.

systemd passes the connection as standard input and output. The request selects nothing.
Each value is "ok" or names every problem. A group without devices is left out.
"""
import json
from pathlib import Path
import subprocess
import sys

RUNNING = {"clean", "active", "active-idle", "write-pending", "read-auto"}
WORN_PERCENT = 90


def array_problem(name):
    md = Path("/sys/block") / name / "md"
    try:
        state = (md / "array_state").read_text().strip()
        if state not in RUNNING:
            return state
        # A striped array has no redundancy and no such file.
        if (md / "level").read_text().strip() != "raid0" and int((md / "degraded").read_text()) > 0:
            return "degraded"
        if any(path.read_text().startswith("faulty") for path in md.glob("dev-*/state")):
            return "faulty member"
    except FileNotFoundError:
        return "missing"
    except (OSError, ValueError):
        return "unreadable"
    return None


def drive_problem(device):
    try:
        result = subprocess.run(["/usr/sbin/smartctl", "-H", "-A", "-j", device], capture_output=True, text=True, timeout=10)
        report = json.loads(result.stdout)
        if not report["smart_status"]["passed"]:
            return "failing"
        if "nvme_smart_health_information_log" in report:
            health = report["nvme_smart_health_information_log"]
            if health["critical_warning"]:
                return "failing"
            if health["media_errors"]:
                return f"{health['media_errors']} media errors"
            if health["percentage_used"] >= WORN_PERCENT:
                return f"{health['percentage_used']}% worn"
        elif "ata_smart_attributes" in report:
            values = {item["id"]: item["raw"]["value"] for item in report["ata_smart_attributes"]["table"]}
            for key, label in ((197, "pending"), (198, "uncorrectable"), (5, "reallocated")):
                if values.get(key):
                    return f"{values[key]} {label} sectors"
    except (OSError, subprocess.SubprocessError, ValueError, KeyError, TypeError):
        return "unreadable"
    return None


def summary(names, check):
    problems = [f"{name.removeprefix('/dev/')} {problem}" for name in names if (problem := check(name))]
    return ", ".join(problems) or "ok"


def main():
    devices = json.loads(Path(sys.argv[1]).read_text())
    method = sys.stdin.buffer.readline(8192).split(b" ")[0]
    # Closing with an unread request resets the connection and can lose the answer.
    for _ in range(100):
        if not sys.stdin.buffer.readline(8192).strip():
            break
    head = "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nConnection: close\r\n"
    if method == b"HEAD":
        sys.stdout.write(head + "\r\n")
        return
    checks = {"raid": (devices["arrays"], array_problem), "smart": (devices["drives"], drive_problem)}
    body = json.dumps({key: summary(names, check) for key, (names, check) in checks.items() if names}) + "\n"
    sys.stdout.write(f"{head}Content-Length: {len(body.encode())}\r\n\r\n{body}")


if __name__ == "__main__":
    main()
