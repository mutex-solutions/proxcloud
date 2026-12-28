#!/usr/bin/python3 -I
import base64
import http.client
import json
import sys
import threading
import urllib.parse


def probe(host, repo, user, token):
    query = urllib.parse.urlencode(dict(service=host, scope=f"repository:{repo}:pull"))
    basic = base64.b64encode(f"{user}:{token}".encode()).decode("ascii")
    # Direct HTTPS to the configured host, with no redirects or proxy environment.
    conn = http.client.HTTPSConnection(host, timeout=3)
    try:
        conn.request("GET", "/token?" + query, headers={"Authorization": "Basic " + basic})
        reply = conn.getresponse()
        if reply.status == 200:
            body = json.loads(reply.read(16384))
            if not isinstance(body, dict) or not body.get("token"):
                return 0
        return reply.status
    except (OSError, http.client.HTTPException, ValueError):
        return 0
    finally:
        conn.close()


def token_status(host, repo, user, token):
    status = 0

    def lookup():
        nonlocal status
        status = probe(host, repo, user, token)

    # Bound the whole probe, including DNS and slow replies, not just socket reads.
    worker = threading.Thread(target=lookup, daemon=True)
    worker.start()
    worker.join(3)
    return status


if __name__ == "__main__":
    user, *hosts = sys.argv[1:]
    request = json.load(sys.stdin)
    host, _, path = request["image"].partition("/")
    repo = path.split("@", 1)[0].split(":", 1)[0]
    token = request.get("serviceAccountToken", "")
    status = 403
    auth = {}
    if host in hosts and repo and token:
        status = token_status(host, repo, user, token)
        # An outage may reuse a warm image; an explicit denial must not.
        if status not in (401, 403):
            auth[host] = dict(username=user, password=token)
    print(json.dumps(dict(apiVersion="credentialprovider.kubelet.k8s.io/v1",
                          kind="CredentialProviderResponse", cacheKeyType="Image",
                          cacheDuration="60s" if status == 200 else "0s", auth=auth)))
