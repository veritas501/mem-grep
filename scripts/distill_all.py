#!/usr/bin/env -S uv run --script
# /// script
# requires-python = ">=3.10"
# dependencies = ["rich>=13"]
# ///
"""Distil the history of this machine into memories, with a progress display.

    scripts/distill_all.py                 # the whole history
    scripts/distill_all.py --since 90d     # sessions written in the last 90 days
    scripts/distill_all.py --yes           # do not ask before starting

mg's first pass marks the existing history read without reading it. This script runs one long
pass in the foreground that takes those marks back (`mg mem run --backfill …`) and shows where
it stands. While it runs, the daemon is stopped (two writers cannot hold the lock); the next
run of mg starts it again. Stop with Ctrl-C at any time and run the script again to go on:
what was distilled is not read twice.

Needs mg on the PATH (or --mg) and a home with settings ($MG_HOME/config.toml).
"""

from __future__ import annotations

import argparse
import json
import os
import re
import shutil
import signal
import subprocess
import sys
import tempfile
import threading
import time
from collections import deque
from pathlib import Path

from rich.console import Console, Group
from rich.live import Live
from rich.panel import Panel
from rich.progress import (
    BarColumn,
    MofNCompleteColumn,
    Progress,
    TextColumn,
    TimeElapsedColumn,
)
from rich.prompt import Confirm
from rich.table import Table
from rich.text import Text

# Measured on this project's own sessions: a session with a signal took about 2.4 minutes
# (distiller calls, then one decision per proposed memory). Only for the estimate shown.
MINUTES_PER_SIGNAL_SESSION = 2.4

PENDING_FOOTER = re.compile(r"^-- (\d+) sessions? with (\d+) unprocessed turns?")
EVENT = re.compile(r"^(?P<ref>\S+:\S+)\s{2}(?P<rest>.*)$")
SINCE = re.compile(r"^(\d+)([hdwmy])$")
UNIT_SECONDS = {
    "h": 3600,
    "d": 86400,
    "w": 7 * 86400,
    "m": 30 * 86400,
    "y": 365 * 86400,
}


def mem_home() -> Path:
    """Where mg keeps its state, as mg itself resolves it."""
    if os.environ.get("MG_HOME"):
        return Path(os.environ["MG_HOME"])
    data = os.environ.get("XDG_DATA_HOME") or str(Path.home() / ".local" / "share")
    return Path(data) / "mem-grep"


def run_mg(
    mg: str, *args: str, env: dict[str, str] | None = None
) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        [mg, *args], check=False, capture_output=True, text=True, env=env
    )


def quiet_env(**extra: str) -> dict[str, str]:
    """The environment for mg calls of this script: they must not start the daemon."""
    return {**os.environ, "MG_NO_DAEMON": "1", **extra}


def cutoff_of(since: str) -> float:
    """The --since value as a Unix time, in the forms mg takes (36h, 7d, 2w, 3m, 1y, 2026-10-01)."""
    if m := SINCE.match(since):
        return time.time() - int(m.group(1)) * UNIT_SECONDS[m.group(2)]
    return time.mktime(time.strptime(since, "%Y-%m-%d"))


def survey(mg: str, cutoff: float) -> dict[str, int]:
    """What a pass over the history would look at: every session on this machine as an empty
    ledger sees it, cut at the --since date. The real ledger is not touched."""
    with tempfile.TemporaryDirectory(prefix="mg-survey-") as tmp:
        Path(tmp, "ledger.json").write_text(
            json.dumps({"started": "2000-01-01T00:00:00Z", "sessions": {}})
        )
        out = run_mg(mg, "mem", "pending", "-n", "0", env=quiet_env(MG_HOME=tmp)).stdout
    counts = {"sessions": 0, "signal": 0, "turns": 0}
    for line in out.splitlines():
        # "<ref>  <YYYY-MM-DD HH:MM>  <dir>  <n> turns new (of n)  signals: …"
        m = re.match(
            r"^\S+\s{2}(\d{4}-\d{2}-\d{2} \d{2}:\d{2})\s{2}.*?(\d+) turns? new", line
        )
        if not m or time.mktime(time.strptime(m.group(1), "%Y-%m-%d %H:%M")) < cutoff:
            continue
        counts["sessions"] += 1
        counts["turns"] += int(m.group(2))
        counts["signal"] += "signals:" in line
    return counts


def pending(mg: str) -> tuple[int, int] | None:
    """Sessions and turns the ledger still has unread; None when mg could not say."""
    res = run_mg(mg, "mem", "pending", "-n", "1", env=quiet_env())
    if res.returncode == 1:
        return 0, 0
    for line in reversed(res.stdout.splitlines()):
        if m := PENDING_FOOTER.match(line):
            return int(m.group(1)), int(m.group(2))
    return None


def own_pid_namespace() -> str:
    """The pid namespace of this process as mg records it in a lock ("pid:[…]"), "" off Linux."""
    try:
        return os.readlink("/proc/self/ns/pid")
    except OSError:
        return ""


def wait_for_pass(home: Path, console: Console, patience: float = 30 * 60) -> None:
    """Wait until nobody holds the lock of a pass, at most `patience` seconds.

    For a daemon that cannot be stopped from here: mg mem run fails at once when the daemon is
    in the middle of a pass. A lock nobody refreshed for half an hour is one mg takes over.
    """
    lock = home / "lock"
    began = time.monotonic()
    told = False
    while time.monotonic() - began < patience:
        try:
            if time.time() - lock.stat().st_mtime > 30 * 60:
                return
        except OSError:
            return  # no lock: nobody is writing
        if not told:
            console.print(
                "A pass of that daemon is in progress; waiting for it to end…"
            )
            told = True
        time.sleep(1)


def stop_daemon(home: Path, console: Console) -> bool:
    """Ask a running daemon to stop and wait until it has given the lock up.

    A daemon in another pid namespace (started from inside an agent's sandbox or a container)
    cannot be signalled from here: its process id names something else in this shell. Then
    nothing is stopped and False is returned.
    """
    lock = home / "daemon.lock"
    try:
        lines = lock.read_text().split()
        pid = int(lines[0])
    except (OSError, ValueError, IndexError):
        return True
    # a lock without a namespace line was written on the machine itself
    namespace = lines[1] if len(lines) > 1 else "pid:[4026531836]"
    if namespace != own_pid_namespace() and own_pid_namespace():
        console.print(
            f"[yellow]A daemon is running in another pid namespace (pid {pid} there): "
            "it was started from inside a sandbox or a container.[/]\n"
            "It cannot be stopped from this shell: stop it where it runs if you can. "
            "While this run holds the lock it waits; a pass of it that is in progress "
            "is waited for first."
        )
        wait_for_pass(home, console)
        return False
    # A lock left by a daemon that died without releasing it still holds its pid, which may by
    # now belong to something else: signal only what is the daemon. mg itself goes by the
    # lock's age (nobody refreshed it for half an hour: no daemon), and so does this.
    try:
        if time.time() - lock.stat().st_mtime > 30 * 60:
            return True
        command = Path(f"/proc/{pid}/cmdline").read_bytes().split(b"\0")
        if Path("/proc").is_dir() and not (
            b"--daemon" in command or command[1:3] == [b"mem", b"daemon"]
        ):
            return True
    except FileNotFoundError:
        if Path("/proc").is_dir():
            return True  # no such process
    except OSError:
        return True
    try:
        os.kill(pid, signal.SIGTERM)
    except OSError:
        return True
    console.print(f"Stopping the daemon (pid {pid}) for the length of this run…")
    for _ in range(100):
        if not lock.exists():
            return True
        time.sleep(0.2)
    console.print(
        "[yellow]The daemon did not stop within 20s; if a pass of it is in progress, mg mem run will say so.[/]"
    )
    return True


class State:
    """What the display shows, filled by the reader of mg's output and by the pending poll."""

    def __init__(self) -> None:
        self.written = self.dropped = self.failed = self.merged = self.promoted = 0
        self.confirmed = self.disputed = 0
        self.sessions_seen: set[str] = set()
        self.current = ""
        self.events: deque[Text] = deque(maxlen=14)
        self.total_turns = self.left_turns = self.left_sessions = 0
        self.summary = ""
        self.lock = threading.Lock()

    def feed(self, line: str) -> None:
        """One line of `mg mem run`."""
        with self.lock:
            if line.startswith("-- "):
                self.summary = line
                return
            style = "dim"
            if m := EVENT.match(line):
                ref, rest = m.group("ref"), m.group("rest")
                self.sessions_seen.add(ref)
                self.current = ref
                if rest.startswith("+ "):
                    self.written += 1
                    self.merged += ", merged:" in rest
                    self.promoted += ", made global:" in rest
                    style = "green"
                elif rest.startswith("dropped "):
                    self.dropped += 1
                    style = "yellow"
                elif "distiller failed" in rest or " failed" in rest:
                    self.failed += "distiller failed" in rest
                    style = "red"
                elif "is confirmed by" in rest:
                    self.confirmed += 1
                    style = "cyan"
                elif "is contradicted by" in rest:
                    self.disputed += 1
                    style = "magenta"
            elif line.startswith(("stopped:", "backfill:", "first pass:")):
                style = "bold"
            self.events.append(
                Text(line, style=style, no_wrap=True, overflow="ellipsis")
            )


def render(state: State, progress: Progress, since: str) -> Group:
    with state.lock:
        counts = Table.grid(padding=(0, 3))
        counts.add_row(
            f"[green]written[/] {state.written}",
            f"[yellow]dropped[/] {state.dropped}",
            f"[red]failed[/] {state.failed}",
            f"merged {state.merged}",
            f"made global {state.promoted}",
            f"[cyan]confirmed[/] {state.confirmed}",
            f"[magenta]disputed[/] {state.disputed}",
        )
        where = Text.assemble(
            ("sessions left ", "dim"), str(state.left_sessions), ("   with memories so far ", "dim"),
            str(len(state.sessions_seen)), ("   now ", "dim"), state.current or "…",
        )  # fmt: skip
        events = (
            Group(*state.events)
            if state.events
            else Text("waiting for the first session…", style="dim")
        )
    return Group(
        Panel(
            Group(progress, where, counts),
            title=f"mg mem run --backfill {since}",
            border_style="blue",
        ),
        Panel(events, title="latest", border_style="dim"),
    )


def main() -> int:
    ap = argparse.ArgumentParser(
        description="Distil this machine's session history into memories, with progress."
    )
    ap.add_argument(
        "--since",
        default="10y",
        help="how far back: 36h, 7d, 2w, 3m, 1y or 2026-10-01 (default: 10y, everything)",
    )
    ap.add_argument(
        "--max-calls",
        type=int,
        default=0,
        help="stop after N distiller calls (default: no limit)",
    )
    ap.add_argument(
        "--mg", default="mg", help="the mg executable (default: mg on the PATH)"
    )
    ap.add_argument("--yes", "-y", action="store_true", help="start without asking")
    args = ap.parse_args()
    console = Console()

    mg = shutil.which(args.mg)
    if not mg:
        console.print(
            f"[red]{args.mg} not found.[/] Install mg (make install) or pass --mg."
        )
        return 2
    home = mem_home()
    if not (home / "config.toml").exists():
        console.print(
            f"[red]{home / 'config.toml'} does not exist:[/] distilling is not set up (docs/mem-distill.md)."
        )
        return 2
    try:
        cutoff = cutoff_of(args.since)
    except ValueError:
        console.print(
            f"[red]--since {args.since}:[/] use 36h, 7d, 2w, 3m, 1y or 2026-10-01"
        )
        return 2

    with console.status("Looking at the sessions on this machine…"):
        found = survey(mg, cutoff)
        memories = len(list((home / "memories").glob("*.md")))
    hours = found["signal"] * MINUTES_PER_SIGNAL_SESSION / 60
    plan = Table.grid(padding=(0, 2))
    plan.add_row("sessions since " + args.since, str(found["sessions"]))
    plan.add_row("of them with a signal (cost model calls)", str(found["signal"]))
    plan.add_row("turns", str(found["turns"]))
    plan.add_row("memories in the store now", str(memories))
    plan.add_row(
        "rough time", f"{hours:.1f} h" if hours >= 1 else f"{hours * 60:.0f} min"
    )
    console.print(
        Panel(plan, title="What a pass over the history covers", border_style="blue")
    )
    console.print(
        "[dim]Sessions already distilled are not read again, so the real work is at most this. "
        "The time is a guess from earlier passes (about 2.4 minutes for a session with a signal).[/]"
    )
    if not args.yes and not Confirm.ask("Start?", default=True):
        return 1

    stop_daemon(home, console)
    cmd = [mg, "mem", "run", "--backfill", args.since]
    if args.max_calls > 0:
        cmd += ["--max-calls", str(args.max_calls)]
    log_path = home / "backfill.log"
    state = State()
    progress = Progress(
        TextColumn("[bold]turns read"), BarColumn(bar_width=None), MofNCompleteColumn(),
        TextColumn("•"), TimeElapsedColumn(), TextColumn("• left {task.fields[eta]}"),
        expand=True,
    )  # fmt: skip
    task = progress.add_task("turns", total=None, eta="-:--:--")
    # rich estimates the time left from the last half minute; the ledger moves once a session,
    # minutes apart, so the estimate here is over the whole run: the turns the bar shows as read,
    # against the time since the first reading. Sessions that end while the pass runs add to the
    # total, never to what was read.
    started: list[float] = []

    def eta(read: int, left: int) -> str:
        now = time.monotonic()
        if not started:
            started.append(now)
        # the first sessions say little: one long session with two new turns reads as days
        if read < 50 or now - started[0] < 600:
            return "-:--:--"
        seconds = int(left * (now - started[0]) / read)
        return f"{seconds // 3600}:{seconds % 3600 // 60:02d}:{seconds % 60:02d}"

    proc = subprocess.Popen(
        cmd,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
        bufsize=1,
        env=quiet_env(),
    )
    done = threading.Event()

    def read_output() -> None:
        with log_path.open("a", encoding="utf-8") as log:
            log.write(f"\n=== {time.strftime('%Y-%m-%d %H:%M:%S')}  {' '.join(cmd)}\n")
            for line in proc.stdout:  # type: ignore[union-attr]
                log.write(line)
                log.flush()
                state.feed(line.rstrip("\n"))

    def poll_pending() -> None:
        # The ledger is the truth about progress: it is saved after every excerpt, and sessions
        # without a signal move it too although they print nothing.
        while not done.is_set():
            if (now := pending(mg)) is not None:
                with state.lock:
                    state.left_sessions, state.left_turns = now
                    # the first reading after the marks were taken back is the whole job
                    state.total_turns = max(state.total_turns, state.left_turns)
                    total, left = state.total_turns, state.left_turns
                if total:
                    progress.update(
                        task,
                        total=total,
                        completed=total - left,
                        eta=eta(total - left, left),
                    )
            done.wait(60)

    reader = threading.Thread(target=read_output, daemon=True)
    poller = threading.Thread(target=poll_pending, daemon=True)
    reader.start()
    poller.start()
    interrupted = False
    with Live(
        render(state, progress, args.since), console=console, refresh_per_second=2
    ) as live:
        while proc.poll() is None:
            try:
                time.sleep(0.5)
                live.update(render(state, progress, args.since))
            except KeyboardInterrupt:
                # mg finishes the call in hand, saves the ledger and stops; a second Ctrl-C kills it
                if interrupted:
                    proc.kill()
                    break
                interrupted = True
                proc.send_signal(signal.SIGINT)
                state.feed("stopping after the call in hand (Ctrl-C again to kill)…")
        reader.join(timeout=5)
        done.set()
        # one last reading, so that the bar shows where the pass really ended
        if (now := pending(mg)) is not None:
            with state.lock:
                state.left_sessions, state.left_turns = now
                state.total_turns = max(state.total_turns, state.left_turns)
                total, final_left = state.total_turns, state.left_turns
            if total:
                progress.update(task, total=total, completed=total - final_left)
        live.update(render(state, progress, args.since))

    left = pending(mg) or (0, 0)
    console.print(state.summary or "[yellow]mg ended without a summary line.[/]")
    console.print(
        f"Still unread: {left[0]} sessions, {left[1]} turns. The whole output is in {log_path}."
    )
    if proc.returncode not in (0, 1) and not interrupted:
        console.print(
            f"[red]mg mem run exited with status {proc.returncode}[/] (see the last lines above)."
        )
    # any run of mg without MG_NO_DAEMON brings the daemon back
    run_mg(mg, "mem", "status")
    console.print(
        "The daemon is running again. Review what is on probation with: mg mem review"
    )
    if left[0] and not interrupted and args.max_calls == 0:
        console.print("[yellow]Run the script again to go on with what is left.[/]")
    return 0 if proc.returncode in (0, 1) else proc.returncode or 1


if __name__ == "__main__":
    sys.exit(main())
