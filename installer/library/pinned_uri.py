#!/usr/bin/python3
"""The `uri` module for an API whose certificate no public CA signed: Proxmox and TrueNAS. The certificate is checked on the
connection that carries the request, before a header is sent. It passes when it is the pinned one, or when it is signed by the
given CA and names the host. `uri` can only do the second, and only with a CA. Runs with the stdlib only."""
import hashlib
import http.client
import json
import ssl
import urllib.parse

from ansible.module_utils.basic import AnsibleModule

DOCUMENTATION = r"""
module: pinned_uri
short_description: HTTPS request to a server with a pinned certificate or a private CA
options:
  url: {required: true, type: str}
  method: {default: GET, type: str}
  headers: {default: {}, type: dict}
  body: {type: raw}
  body_format: {default: json, choices: [json, form-urlencoded], type: str}
  status_code: {default: [200], type: list, elements: int}
  timeout: {default: 60, type: int}
  fingerprint: {default: "", type: str, description: "SHA-256 of the certificate, in hex, with or without colons"}
  ca: {default: "", type: str, description: "PEM bundle"}
"""


def connect(url, fingerprint, ca, timeout):
    """(connection, fingerprint seen). The connection is None when the certificate is not trusted; nothing was sent then."""
    if url.scheme == "http" and url.hostname in ("127.0.0.1", "::1", "localhost"):
        return http.client.HTTPConnection(url.hostname, url.port, timeout=timeout), ""  # a forward on this machine
    if url.scheme != "https":
        raise ValueError("a login is only sent over https")
    unchecked = ssl.create_default_context()
    unchecked.check_hostname, unchecked.verify_mode = False, ssl.CERT_NONE  # compared below
    c = http.client.HTTPSConnection(url.hostname, url.port, timeout=timeout, context=unchecked)
    c.connect()
    digest = hashlib.sha256(c.sock.getpeercert(True)).hexdigest().upper()
    seen = ":".join(digest[i:i + 2] for i in range(0, 64, 2))
    if digest != fingerprint.replace(":", "").strip().upper():
        c.close()
        c = None
        if ca:
            trusted = ssl.create_default_context(cadata=ca)
            trusted.verify_flags &= ~ssl.VERIFY_X509_STRICT  # Python 3.13 sets it; older private CAs lack the extensions it wants
            c = http.client.HTTPSConnection(url.hostname, url.port, timeout=timeout, context=trusted)
            try:
                c.connect()
            except ssl.SSLCertVerificationError:
                c = None
    if c:
        c.auto_open = 0  # never a second connection that nobody checked
    return c, seen


def main():
    m = AnsibleModule(argument_spec=dict(
        url=dict(type="str", required=True),
        method=dict(type="str", default="GET"),
        headers=dict(type="dict", default={}, no_log=True),
        body=dict(type="raw"),
        body_format=dict(type="str", default="json", choices=["json", "form-urlencoded"]),
        status_code=dict(type="list", elements="int", default=[200]),
        timeout=dict(type="int", default=60),
        fingerprint=dict(type="str", default=""),
        ca=dict(type="str", default=""),
    ), supports_check_mode=False)
    p = m.params
    body, headers = p["body"], dict(p["headers"])
    if body is not None:
        form = p["body_format"] == "form-urlencoded"
        headers["Content-Type"] = "application/x-www-form-urlencoded" if form else "application/json"
        body = urllib.parse.urlencode({k: v for k, v in body.items() if v is not None}, doseq=True) if form else json.dumps(body)
    url = urllib.parse.urlsplit(p["url"])
    c = None
    try:
        c, seen = connect(url, p["fingerprint"], p["ca"], p["timeout"])
        if c is None:
            m.fail_json(status=-1, fingerprint=seen, msg=(
                "%s shows the certificate %s. It is not the pinned one%s. Nothing was sent. If it was renewed on purpose, see "
                "\"A renewed certificate\" in docs/install.md." % (url.netloc, seen, " and pve.cluster_ca does not vouch for it" if p["ca"] else "")))
        c.request(p["method"], url.path + ("?" + url.query if url.query else ""), body, headers)
        r = c.getresponse()
        status, reason, raw = r.status, r.reason, r.read()
    except (OSError, ValueError, http.client.HTTPException) as e:
        m.fail_json(status=-1, msg="%s %s: %s" % (p["method"], p["url"], e))
    finally:
        if c:
            c.close()
    result = dict(status=status, url=p["url"])
    try:
        result["json"] = json.loads(raw)
    except ValueError:
        result["content"] = raw.decode(errors="replace")
    if status not in p["status_code"]:
        m.fail_json(msg="%s %s: status %s and not %s: %s" % (p["method"], p["url"], status, p["status_code"], reason), **result)
    m.exit_json(**result)


if __name__ == "__main__":
    main()
