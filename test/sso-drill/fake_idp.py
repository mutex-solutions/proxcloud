# The sign-in drill's identity providers (test/sso-drill/run.sh). Standard library only.
#   :443  answers on Google's host names (accounts.google.com, oauth2.googleapis.com, openidconnect.googleapis.com,
#         www.googleapis.com) with the drill's own certificate, so Keycloak's own Google provider runs unchanged.
#   :80   an organization's own OIDC issuer (ORG_ISS), with a discovery document, a second one below /b, and one below
#         each /<GUID>/v2.0, the form of a Microsoft Entra tenant.
#         /saml/... is SAML metadata of one entity ID with the certificates the path names: signing, encryption, any
#         (no use), or none. There is no SAML sign-in.
# There is no account chooser: the drill posts the identity it wants as JSON (form field "claims") to the
# authorization endpoint, and the code it gets back yields exactly those claims. The key "_userinfo" holds claims that
# only UserInfo answers, over the others. Never run it anywhere else.
import base64
import hashlib
import json
import os
import re
import secrets
import ssl
import threading
import time
import urllib.parse
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

ORG_ISS = os.environ["ORG_ISS"]
ENTRA = re.compile(r"(/[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}/v2\.0)(/.*)")
CODES, TOKENS = {}, {}


def b64u(b):
    return base64.urlsafe_b64encode(b).rstrip(b"=").decode()


def rsa_key(pem):
    """n, e, d of a PKCS#1 RSA private key (openssl genrsa -traditional)."""
    der = base64.b64decode("".join(line for line in pem.splitlines() if "-----" not in line))

    def read(i):
        tag, length = der[i], der[i + 1]
        i += 2
        if length & 0x80:
            n = length & 0x7F
            length = int.from_bytes(der[i:i + n], "big")
            i += n
        return tag, i, i + length

    _, i, end = read(0)  # SEQUENCE
    ints = []
    while i < end:
        _, start, i = read(i)
        ints.append(int.from_bytes(der[start:i], "big"))
    return ints[1], ints[2], ints[3]


N, E, D = rsa_key(open("/drill/sign.key").read())
KLEN = (N.bit_length() + 7) // 8
CERTS = ["".join(line for line in open(f).read().split("-----BEGIN CERTIFICATE-----")[1].splitlines() if "-----" not in line)
         for f in ("/drill/tls.crt", "/drill/ca.pem")]
KID = "drill-" + hashlib.sha256(str(N).encode()).hexdigest()[:12]


def sign(claims):
    head = b64u(json.dumps({"alg": "RS256", "typ": "JWT", "kid": KID}).encode())
    signed = (head + "." + b64u(json.dumps(claims).encode())).encode()
    digest = bytes.fromhex("3031300d060960864801650304020105000420") + hashlib.sha256(signed).digest()
    block = b"\x00\x01" + b"\xff" * (KLEN - len(digest) - 3) + b"\x00" + digest
    return signed.decode() + "." + b64u(pow(int.from_bytes(block, "big"), D, N).to_bytes(KLEN, "big"))


class Google(BaseHTTPRequestHandler):
    ISS = "https://accounts.google.com"

    def log_message(self, *args):
        pass

    def send(self, code, body=b"", headers=None):
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        for key, value in (headers or {}).items():
            self.send_header(key, value)
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        path = urllib.parse.urlsplit(self.path).path
        if path == "/.well-known/openid-configuration":
            i = self.ISS
            return self.send(200, json.dumps({
                "issuer": i, "authorization_endpoint": i + "/o/oauth2/v2/auth", "token_endpoint": i + "/token",
                "userinfo_endpoint": i + "/v1/userinfo", "jwks_uri": i + "/oauth2/v3/certs",
                "response_types_supported": ["code"], "subject_types_supported": ["public"],
                "id_token_signing_alg_values_supported": ["RS256"], "scopes_supported": ["openid", "email", "profile"],
                "token_endpoint_auth_methods_supported": ["client_secret_post", "client_secret_basic"]}).encode())
        if path == "/v1/userinfo":
            entry = TOKENS.get((self.headers.get("Authorization") or "")[7:])
            return self.send(200, json.dumps(entry).encode()) if entry else self.send(401, b'{"error":"invalid_token"}')
        if path == "/oauth2/v3/certs":
            jwk = {"kty": "RSA", "kid": KID, "use": "sig", "alg": "RS256", "n": b64u(N.to_bytes(KLEN, "big")),
                   "e": b64u(E.to_bytes(3, "big"))}
            return self.send(200, json.dumps({"keys": [jwk]}).encode())
        return self.send(404, b'{"error":"not_found"}')

    def do_POST(self):
        path = urllib.parse.urlsplit(self.path).path
        length = int(self.headers.get("Content-Length") or 0)
        form = {k: v[0] for k, v in urllib.parse.parse_qs(self.rfile.read(length).decode()).items()}
        if path == "/o/oauth2/v2/auth":
            code = secrets.token_urlsafe(24)
            CODES[code] = {"claims": json.loads(form["claims"]), "nonce": form.get("nonce"), "client_id": form.get("client_id")}
            query = {"code": code, "state": form.get("state", "")}
            return self.send(302, headers={"Location": form["redirect_uri"] + "?" + urllib.parse.urlencode(query)})
        if path == "/token":
            client = form.get("client_id")
            auth = self.headers.get("Authorization") or ""
            if auth.startswith("Basic "):
                client = urllib.parse.unquote(base64.b64decode(auth[6:]).decode().partition(":")[0])
            entry = CODES.pop(form.get("code", ""), None)
            if not entry or entry["client_id"] != client:
                return self.send(400, b'{"error":"invalid_grant"}')
            now = int(time.time())
            claims = dict(entry["claims"])
            userinfo = dict(claims, **claims.pop("_userinfo", {}))
            id_token = dict(claims, iss=self.ISS, aud=client, azp=client, iat=now, exp=now + 600)
            if entry["nonce"]:
                id_token["nonce"] = entry["nonce"]
            access = secrets.token_urlsafe(24)
            TOKENS[access] = userinfo
            return self.send(200, json.dumps({"access_token": access, "token_type": "Bearer", "expires_in": 3600,
                                              "scope": "openid email profile", "id_token": sign(id_token)}).encode())
        return self.send(404, b'{"error":"not_found"}')


class Org(Google):
    def do_GET(self):
        if self.path.startswith("/saml/"):
            keys = "".join('<md:KeyDescriptor%s><ds:KeyInfo><ds:X509Data><ds:X509Certificate>%s</ds:X509Certificate></ds:X509Data>'
                           '</ds:KeyInfo></md:KeyDescriptor>' % ("" if use == "any" else ' use="%s"' % use, CERTS[i % 2])
                           for i, use in enumerate(self.path[6:].split("/")) if use != "none")
            return self.send(200, ('<md:EntityDescriptor xmlns:md="urn:oasis:names:tc:SAML:2.0:metadata" '
                                   'xmlns:ds="http://www.w3.org/2000/09/xmldsig#" entityID="%s/saml"><md:IDPSSODescriptor '
                                   'protocolSupportEnumeration="urn:oasis:names:tc:SAML:2.0:protocol">%s<md:SingleSignOnService '
                                   'Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-POST" Location="%s/saml-sign-in"/>'
                                   '</md:IDPSSODescriptor></md:EntityDescriptor>' % (ORG_ISS, keys, ORG_ISS)).encode())
        return super().do_GET()

    def parse_request(self):
        ok = super().parse_request()
        self.ISS = ORG_ISS
        if ok and self.path.startswith("/b/"):
            self.ISS, self.path = ORG_ISS + "/b", self.path[2:]
        elif ok and (tenant := ENTRA.fullmatch(self.path)):
            self.ISS, self.path = ORG_ISS + tenant[1], tenant[2]
        return ok


context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
context.load_cert_chain("/drill/tls.crt", "/drill/tls.key")
google = ThreadingHTTPServer(("0.0.0.0", 443), Google)
google.socket = context.wrap_socket(google.socket, server_side=True)
threading.Thread(target=ThreadingHTTPServer(("0.0.0.0", 80), Org).serve_forever, daemon=True).start()
print("fake identity providers ready", flush=True)
google.serve_forever()
