"""The drill's tool inside its servers, put there by user data. `serve` is the listener; every other word is one probe that
prints one line of JSON and ends with code 0 when it could run, whatever it found."""
import errno
import hashlib
import ipaddress
import json
import os
import socket
import subprocess
import sys
import threading
import time

PORT = 7000
MARK = "peerdrill-clear-text"  # what a capture looks for
STATE = "/run/peerdrill-%s.json"
SHUT = (errno.ECONNREFUSED, errno.EHOSTUNREACH, errno.ENETUNREACH, errno.ETIMEDOUT)  # what the network says of a closed door


def take(f, size):
    digest = hashlib.sha256()
    while size:
        block = f.read(min(size, 1 << 20))
        if not block:
            raise EOFError("the stream ended early")
        digest.update(block)
        size -= len(block)
    return digest.hexdigest()


def give(conn, size):
    digest, block = hashlib.sha256(), os.urandom(1 << 20)
    while size:
        part = block[:size]
        conn.sendall(part)
        digest.update(part)
        size -= len(part)
    return digest.hexdigest()


def answer(conn, peer):
    with conn, conn.makefile("rb") as f:
        word, _, size = f.readline().decode().strip().partition(" ")
        if word == "who":
            conn.sendall(peer.encode())
        elif word == "echo":
            for line in f:
                conn.sendall(line)
        elif word == "put":
            conn.sendall(take(f, int(size)).encode())
        elif word == "get":
            conn.sendall(give(conn, int(size)).encode())


def serve():
    with socket.create_server(("", PORT), backlog=64) as s:
        while True:
            conn, peer = s.accept()
            threading.Thread(target=answer, args=(conn, peer[0]), daemon=True).start()


def tcp(host, port):
    """Whether the port takes a connection and, for the drill's own listener, which source address it saw. Any error that
    is not the network's answer ends the probe: it did not run, or the port was open and the listener said nothing."""
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as s:
        s.connect((host, int(port)))  # sends nothing, and fails when this server itself has no route
    try:
        c = socket.create_connection((host, int(port)), timeout=3)
    except OSError as e:
        if not isinstance(e, socket.timeout) and e.errno not in SHUT:
            raise
        return {"ok": False, "why": type(e).__name__}
    with c:
        if int(port) != PORT:
            return {"ok": True}
        c.sendall(b"who\n")
        return {"ok": True, "seen": c.recv(64).decode()}


def ping(host):
    run = subprocess.run(["ping", "-n", "-c", "1", "-W", "2", host], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    if run.returncode not in (0, 1):  # also one that a signal ended
        sys.exit("ping could not run")
    return {"ok": run.returncode == 0}


def stream(name, host):
    """Keeps one connection open in the background and notes each echo. Returns after the first one."""
    if os.path.exists(STATE % name):
        os.remove(STATE % name)
    subprocess.Popen([sys.executable, __file__, "stream-run", name, host], start_new_session=True,
                     stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    for _ in range(120):
        time.sleep(0.1)
        if os.path.exists(STATE % name):
            return {"ok": True}
    return {"ok": False}


def knock(host):
    """A connection as soon as the network lets it through, for ten seconds."""
    end = time.monotonic() + 10
    while True:
        try:
            return socket.create_connection((host, PORT), timeout=0.5)
        except OSError:
            if time.monotonic() > end:
                raise


def stream_run(name, host):
    with knock(host) as c:
        c.settimeout(None)
        c.sendall(b"echo\n")

        def send():
            while True:
                c.sendall((MARK + "\n").encode())
                time.sleep(0.3)

        threading.Thread(target=send, daemon=True).start()
        while c.recv(4096):
            with open(STATE % name + ".new", "w") as f:
                f.write(str(time.time()))
            os.replace(STATE % name + ".new", STATE % name)


def age(name):
    """Seconds since the stream had its last echo."""
    with open(STATE % name) as f:
        return {"age": time.time() - float(f.read())}


def bulk(host, size):
    size, same = int(size), []
    for word in ("put", "get"):
        with socket.create_connection((host, PORT), timeout=60) as c, c.makefile("rb") as f:
            c.sendall(("%s %d\n" % (word, size)).encode())
            mine = give(c, size) if word == "put" else take(f, size)
            same.append(f.read(64).decode() == mine)
    return {"ok": all(same)}


def udp(host, size):
    """Sends with "do not fragment" twice: an ICMP answer to the first makes the second fail with the path's size."""
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as s:
        s.setsockopt(socket.IPPROTO_IP, 10, 2)  # IP_MTU_DISCOVER, IP_PMTUDISC_DO
        s.connect((host, PORT))
        for _ in range(5):
            try:
                s.send(bytes(int(size)))
            except OSError as e:
                return {"ok": e.errno == 90, "mtu": s.getsockopt(socket.IPPROTO_IP, 14)}  # EMSGSIZE, IP_MTU
            time.sleep(0.5)
    return {"ok": False}


def addr(cidr):
    """This server's own address in a range."""
    net = ipaddress.ip_network(cidr)
    found = [a["local"] for link in json.loads(subprocess.check_output(["ip", "-j", "-4", "addr"])) for a in link["addr_info"]]
    return {"addr": next(a for a in found if ipaddress.ip_address(a) in net)}


if __name__ == "__main__":
    word, args = sys.argv[1].replace("-", "_"), sys.argv[2:]
    result = globals()[word](*args)
    if result is not None:
        print(json.dumps(result))
