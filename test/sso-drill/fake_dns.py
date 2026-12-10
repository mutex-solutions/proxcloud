# The sign-in drill's DNS server (test/sso-drill/run.sh): the API's only upstream, so that its own domain check
# (a TXT lookup) can verify an organization's domain. Answers TXT queries from /drill/dns/txt.json ({"name": ["value"]}),
# read again on every query; every other question gets NXDOMAIN. Standard library only.
import json
import socket
import struct

sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
sock.bind(("0.0.0.0", 53))
print("fake dns ready", flush=True)
while True:
    data, peer = sock.recvfrom(1500)
    try:
        tid = struct.unpack(">H", data[:2])[0]
        i, labels = 12, []
        while data[i]:
            labels.append(data[i + 1:i + 1 + data[i]].decode("ascii", "replace"))
            i += 1 + data[i]
        qtype = struct.unpack(">H", data[i + 1:i + 3])[0]
        try:
            records = json.load(open("/drill/dns/txt.json")).get(".".join(labels).lower(), []) if qtype == 16 else []
        except (OSError, ValueError):
            records = []
        answers = b""
        for value in records:
            rdata = bytes([len(value.encode())]) + value.encode()
            answers += b"\xc0\x0c" + struct.pack(">HHIH", 16, 1, 30, len(rdata)) + rdata
        header = struct.pack(">HHHHHH", tid, 0x8180 if answers else 0x8183, 1, len(records), 0, 0)
        sock.sendto(header + data[12:i + 5] + answers, peer)
    except Exception as error:  # a malformed packet is logged, never fatal
        print("fake dns: %s" % error, flush=True)
