"""Markov script protocol v1. Invoked with python3 -I -c, never installed."""
import json
import os
import selectors
import signal
import struct
import subprocess
import sys
import tempfile


def read_exact(size):
    data = sys.stdin.buffer.read(size)
    if len(data) != size:
        raise ValueError()
    return data


def envelope():
    version, meta, source, payload = struct.unpack(">4sIII", read_exact(16))
    if version != b"MKV1" or meta > 65536 or max(source, payload) > 1048576:
        raise ValueError()
    spec = json.loads(read_exact(meta))
    body, data = read_exact(source), read_exact(payload)
    if sys.stdin.buffer.read(1):
        raise ValueError()
    timeout = spec["timeout"]
    if type(timeout) is not int or not 1 <= timeout <= 300:
        raise ValueError()
    return spec, body, data


def frame(kind, data):
    sys.stdout.buffer.write(struct.pack(">cI", kind, len(data)) + data)
    sys.stdout.buffer.flush()


def stop(*unused):
    raise TimeoutError()


def run(spec, body, data):
    env = {"PATH": os.defpath}
    env.update(spec["env"])
    with tempfile.TemporaryDirectory(prefix="markov-") as directory:
        path = os.path.join(directory, "script")
        with open(path, "xb") as script:
            script.write(body)
        with tempfile.TemporaryFile() as stdin, selectors.DefaultSelector() as streams:
            stdin.write(data)
            stdin.seek(0)
            child = subprocess.Popen(
                [spec["interpreter"], path] + spec["args"],
                env=env, cwd=spec["cwd"], stdin=stdin,
                stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                start_new_session=True,
            )
            try:
                signal.setitimer(signal.ITIMER_REAL, spec["timeout"])
                streams.register(child.stdout, selectors.EVENT_READ, b"O")
                streams.register(child.stderr, selectors.EVENT_READ, b"D")
                while streams.get_map():
                    for key, _ in streams.select():
                        chunk = os.read(key.fd, 32768)
                        if chunk:
                            frame(key.data, chunk)
                        else:
                            streams.unregister(key.fileobj)
                return child.wait()
            finally:
                signal.setitimer(signal.ITIMER_REAL, 0)
                for sig in (signal.SIGHUP, signal.SIGTERM):
                    signal.signal(sig, signal.SIG_IGN)
                try:
                    os.killpg(child.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
                child.wait()


os.umask(0o077)
for sig in (signal.SIGALRM, signal.SIGHUP, signal.SIGTERM):
    signal.signal(sig, stop)
try:
    request = envelope()
except Exception:
    frame(b"E", b"invalid envelope")
else:
    try:
        status = run(*request)
    except TimeoutError:
        frame(b"E", b"child timeout")
    except OSError:
        frame(b"E", b"interpreter or directory unavailable")
    except Exception:
        frame(b"E", b"bootstrap failed")
    else:
        frame(b"X", struct.pack(">i", status))
