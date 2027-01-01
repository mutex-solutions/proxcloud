#!/usr/bin/env python3
"""The sign-in drill's scenarios (run.sh starts the stack; docs/ci-release.md, "The sign-in drill").

A scripted browser (cookie jar, no JavaScript) signs in through Keycloak as the console does: client proxcloud-ui,
PKCE, kc_idp_hint. The fake identity providers return the claims each step asks for. Every scenario ends in checks
on Keycloak (admin API) and on the API; a failed check is printed and the drill exits 1 after the last scenario.
Standard library only.
"""
import base64
import email as mailparser
import email.policy
import glob
import hashlib
import hmac
import html.parser
import http.cookiejar
import json
import os
import secrets
import ssl
import struct
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
import uuid
import zlib

KC = "http://localhost:18082"
REALM = KC + "/realms/clients"
ADMIN = KC + "/admin/realms/clients"
API = "http://127.0.0.1:18090/api/v1"
FAKE_GOOGLE = "https://127.0.0.1:18443"  # where this host reaches the fake answering on Google's names
GOOGLE_HOSTS = {"accounts.google.com", "oauth2.googleapis.com", "openidconnect.googleapis.com", "www.googleapis.com"}
ORG_ISS = "http://172.29.199.10"
APP = "https://" + os.environ["APP_HOST"]
CALLBACK = APP + "/callback"
DIR = os.environ["DRILL_DIR"]
COMPOSE = json.loads(os.environ["DRILL_COMPOSE"])
os.environ["KC_CLI_PASSWORD"] = os.environ["KC_ADMIN_PASSWORD"]  # for kcadm.sh inside the container
MAIL, ORG_DOMAIN = "people.test", "orgco.test"  # outside drill.test, which the portal's own hosts reserve
FIRST, POST = "proxcloud first login", "proxcloud post login"
LOOPS = 50  # each race, every run (docs/ci-release.md: a loop of a race test is never shortened)
PASSWORD = secrets.token_urlsafe(18)  # every password account of the drill

FAILED = []


def check(name, ok, detail=""):
    print("%s  %s%s" % ("PASS" if ok else "FAIL", name, (": " + detail) if detail else ""), flush=True)
    if not ok:
        FAILED.append(name)
    return ok


def raw(method, url, body=None, headers=None, timeout=30):
    request = urllib.request.Request(url, body, method=method, headers=headers or {})
    try:
        with urllib.request.urlopen(request, timeout=timeout) as answer:
            return answer.status, answer.read().decode("utf-8", "replace")
    except urllib.error.HTTPError as error:
        return error.code, error.read().decode("utf-8", "replace")


def form(data):
    return urllib.parse.urlencode(data).encode()


def claims_of(token):
    part = token.split(".")[1]
    return json.loads(base64.urlsafe_b64decode(part + "=" * (-len(part) % 4)))


# ---------------------------------------------------------------- Keycloak, as the operator
class Admin:
    token, expires = None, 0

    def bearer(self):
        if time.time() > self.expires - 20:
            status, text = raw("POST", KC + "/realms/master/protocol/openid-connect/token", form(
                {"grant_type": "password", "client_id": "admin-cli", "username": "admin",
                 "password": os.environ["KC_ADMIN_PASSWORD"]}), {"Content-Type": "application/x-www-form-urlencoded"})
            if status != 200:
                raise RuntimeError("Keycloak admin token: %s" % status)
            answer = json.loads(text)
            self.token, self.expires = answer["access_token"], time.time() + answer["expires_in"]
        return self.token

    def call(self, method, path, data=None, ok=(200, 201, 204)):
        status, text = raw(method, ADMIN + path, json.dumps(data).encode() if data is not None else None,
                           {"Authorization": "Bearer " + self.bearer(), "Content-Type": "application/json"})
        if ok and status not in ok:
            raise RuntimeError("%s %s: %s %s" % (method, path, status, text[:200]))
        return json.loads(text) if text.strip()[:1] in ("{", "[") else text

    def users(self, email):
        return self.call("GET", "/users?exact=true&briefRepresentation=false&email=" + urllib.parse.quote(email))

    def user(self, email):
        found = self.users(email)
        return found[0] if len(found) == 1 else None

    def links(self, user_id):
        return sorted((f["identityProvider"], f["userId"]) for f in self.call("GET", "/users/%s/federated-identity" % user_id))

    def linked(self, alias, external_id):
        """The accounts that hold the link (alias, external id)."""
        return self.call("GET", "/users?idpAlias=%s&idpUserId=%s" % (alias, urllib.parse.quote(external_id)))

    def count(self):
        return int(self.call("GET", "/users/count"))

    def make_user(self, email, verified, password=PASSWORD):
        self.call("POST", "/users", {"username": email, "email": email, "emailVerified": verified, "enabled": True})
        user_id = self.user(email)["id"]
        if password:
            self.call("PUT", "/users/%s/reset-password" % user_id, {"type": "password", "value": password, "temporary": False})
        return user_id

    def idp(self, alias):
        return self.call("GET", "/identity-provider/instances/" + alias)

    def flows(self):
        return {f["alias"]: f["id"] for f in self.call("GET", "/authentication/flows")}


ADMIN_API = Admin()


# ---------------------------------------------------------------- the browser
class Page(html.parser.HTMLParser):
    """The forms and links of a Keycloak page, and its visible text."""

    def __init__(self, text):
        super().__init__(convert_charrefs=True)
        self.forms, self.links, self.words, self._skip, self._form = [], [], [], 0, None
        self.feed(text)

    def handle_starttag(self, tag, attrs):
        a = {k: v or "" for k, v in attrs}
        if tag in ("script", "style"):
            self._skip += 1
        elif tag == "form":
            self._form = {"action": a.get("action", ""), "inputs": {}, "buttons": {}}
            self.forms.append(self._form)
        elif tag in ("input", "select", "textarea") and self._form is not None and a.get("name"):
            if a.get("type") == "submit":
                self._form["buttons"][a["name"]] = a.get("value", "")
            else:
                self._form["inputs"].setdefault(a["name"], a.get("value", ""))
        elif tag == "button" and self._form is not None and a.get("name"):
            self._form["buttons"][a["name"]] = a.get("value", "")
        elif tag == "a":
            self.links.append(a)

    def handle_endtag(self, tag):
        if tag in ("script", "style"):
            self._skip -= 1
        elif tag == "form":
            self._form = None

    def handle_data(self, data):
        if not self._skip and data.strip():
            self.words.append(" ".join(data.split()))

    def text(self):
        return " ".join(self.words)

    def form_with(self, name):
        return next((f for f in self.forms if name in f["inputs"]), None)

    def provider_link(self, alias):
        return next((l["href"] for l in self.links if l.get("id") == "social-" + alias), None)


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


class AnyCookie(http.cookiejar.DefaultCookiePolicy):
    def return_ok_secure(self, cookie, request):
        return True  # Keycloak marks its cookies Secure; the drill reaches it on http://localhost


class Browser:
    def __init__(self):
        context = ssl.create_default_context(cafile=DIR + "/ca.pem")
        context.check_hostname = False  # the fake's certificate names Google's hosts; this host reaches it on 127.0.0.1
        self.opener = urllib.request.build_opener(NoRedirect, urllib.request.HTTPCookieProcessor(
            http.cookiejar.CookieJar(AnyCookie())), urllib.request.HTTPSHandler(context=context))

    def fetch(self, method, url, data=None):
        parts = urllib.parse.urlsplit(url)
        real = FAKE_GOOGLE + url[url.index(parts.path):] if parts.hostname in GOOGLE_HOSTS else url
        request = urllib.request.Request(real, form(data) if data is not None else None, method=method)
        try:
            answer = self.opener.open(request, timeout=30)
        except urllib.error.HTTPError as error:
            answer = error
        location = answer.headers.get("Location")
        return answer.status, urllib.parse.urljoin(url, location) if location else None, answer.read().decode("utf-8", "replace")


def pkce():
    verifier = secrets.token_urlsafe(48)
    return verifier, base64.urlsafe_b64encode(hashlib.sha256(verifier.encode()).digest()).rstrip(b"=").decode()


def authorize_url(client, redirect, challenge, hint=None, extra=None):
    query = {"client_id": client, "redirect_uri": redirect, "response_type": "code", "scope": "openid",
             "state": secrets.token_hex(8), "nonce": secrets.token_hex(8), "code_challenge": challenge,
             "code_challenge_method": "S256"}
    if hint:
        query["kc_idp_hint"] = hint
    query.update(extra or {})
    return REALM + "/protocol/openid-connect/auth?" + urllib.parse.urlencode(query)


def exchange(code, verifier, client, redirect):
    status, text = raw("POST", REALM + "/protocol/openid-connect/token", form(
        {"grant_type": "authorization_code", "client_id": client, "code": code, "redirect_uri": redirect,
         "code_verifier": verifier}), {"Content-Type": "application/x-www-form-urlencoded"})
    if status != 200:
        return {"end": "token-refused", "status": status}
    tokens = json.loads(text)
    return {"end": "signed-in", "access_token": tokens["access_token"], "claims": claims_of(tokens["id_token"])}


def is_fake(url):
    host = urllib.parse.urlsplit(url).hostname
    return host in GOOGLE_HOSTS or "http://%s" % host == ORG_ISS


def follow(browser, url, identities, act=None, client="proxcloud-ui", redirect=CALLBACK, verifier=None, max_hops=25):
    """Follow a sign-in from url. At a fake provider the next identity of the list answers (its claims); at a
    Keycloak page act(page, state) returns the next request (method, url, data) or None to stop there.
    Returns the hops [(host, status, page or None)] and the end."""
    identities, hops, state, method, data = list(identities), [], {}, "GET", None
    for _ in range(max_hops):
        if is_fake(url) and method == "GET":
            if not identities:
                return hops, {"end": "provider-reached", "url": url}
            query = {k: v[0] for k, v in urllib.parse.parse_qs(urllib.parse.urlsplit(url).query).items()}
            method, data = "POST", dict(query, claims=json.dumps(identities.pop(0)))
            url = url.split("?")[0]
        status, location, text = browser.fetch(method, url, data)
        host = urllib.parse.urlsplit(url).netloc
        page = Page(text) if "<html" in text[:600].lower() else None
        hops.append((host, status, page))
        if location:
            if location.startswith(redirect):
                query = {k: v[0] for k, v in urllib.parse.parse_qs(urllib.parse.urlsplit(location).query).items()}
                if "code" not in query:
                    return hops, {"end": "app-error", "error": query.get("error")}
                return hops, exchange(query["code"], verifier, client, redirect) if verifier else {"end": "code"}
            url, method, data = location, "GET", None
            continue
        if page is not None and status == 200 and act:
            step = act(page, state)
            if step:
                method, target, data = step
                url = urllib.parse.urljoin(url, target)
                continue
        return hops, {"end": "page" if page else "status", "status": status, "text": page.text()[:300] if page else text[:200]}
    return hops, {"end": "loop"}


def sign_in(browser, hint, identities, act=None, client="proxcloud-ui", redirect=CALLBACK, extra=None):
    verifier, challenge = pkce()
    return follow(browser, authorize_url(client, redirect, challenge, hint, extra), identities, act, client, redirect, verifier)


def keycloak_answers(hops):
    """The answers of the Keycloak host that were not a redirect: the pages a person would have seen."""
    return [(status, p.text()[:120] if p else "") for host, status, p in hops if host == "localhost:18082" and not 300 <= status < 400]


def google(sub, email, verified=True):
    identity = {"sub": sub, "email_verified": verified, "name": "Drill " + sub, "given_name": "Drill", "family_name": sub}
    if email is not None:
        identity["email"] = email
    return identity


# ---------------------------------------------------------------- page actions
def type_password(password, username=None):
    """Type the password once (and the address on the plain sign-in page, where the field is empty)."""
    def act(page, state):
        f = page.form_with("password")
        if not f or state.get("typed"):
            return None
        state["typed"] = True
        fields = dict(f["inputs"], password=password)
        if username:
            fields["username"] = username
        return "POST", f["action"], fields
    return act


def press_provider(alias):
    def act(page, state):
        href = page.provider_link(alias)
        if not href or state.get("pressed"):
            return None
        state["pressed"] = True
        return "GET", href, None
    return act


def press_button(name, value=""):
    """Submit the page's form that has the button name (once)."""
    def act(page, state):
        f = next((f for f in page.forms if name in f["buttons"]), None)
        if not f or state.get("pressed_" + name):
            return None
        state["pressed_" + name] = True
        return "POST", f["action"], dict(f["inputs"], **{name: value})
    return act


def chain(*acts):
    def act(page, state):
        return next((step for step in (a(page, state) for a in acts) if step), None)
    return act


def totp(secret, at=None):
    counter = int((at or time.time()) // 30)
    digest = hmac.new(secret.encode(), struct.pack(">Q", counter), hashlib.sha1).digest()
    offset = digest[-1] & 15
    return "%06d" % ((struct.unpack(">I", digest[offset:offset + 4])[0] & 0x7FFFFFFF) % 1000000)


def type_code(code, seen=None):
    """Type a one-time code once; seen gets whether the page showed an error."""
    def act(page, state):
        f = page.form_with("otp")
        if not f or state.get(code):
            return None
        state[code] = True
        if seen is not None:
            seen.append("Invalid" in page.text())
        return "POST", f["action"], dict(f["inputs"], otp=code)
    return act


def next_second(token):
    """Wait until Keycloak stamps a new token later than this one."""
    time.sleep(max(0, claims_of(token)["iat"] + 1.1 - time.time()))


def next_window():
    time.sleep(31 - time.time() % 30)  # Keycloak refuses a code it has already taken


# ---------------------------------------------------------------- the API
def api(method, path, token=None, body=None):
    headers = {"Content-Type": "application/json", "Accept": "application/json"}
    if token:
        headers["Authorization"] = "Bearer " + token
    status, text = raw(method, API + path, json.dumps(body).encode() if body is not None else None, headers)
    return status, unwrap(status, text)


def unwrap(status, text):
    """The data of a successful answer. A refusal stays as it is, so that verdict sees the whole envelope."""
    try:
        answer = json.loads(text)
    except ValueError:
        return text[:300]
    return answer.get("data", answer) if status < 400 and isinstance(answer, dict) else answer


def api_user(token):
    """POST /user as the console sends it after a sign-in (init=1: get-or-create from the claims, binds)."""
    status, text = raw("POST", API + "/user", b"init=1", {"Authorization": "Bearer " + token, "Accept": "application/json",
                                                          "Content-Type": "application/x-www-form-urlencoded"})
    return status, unwrap(status, text)


def compose(*args):
    subprocess.run(COMPOSE + list(args), check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)


def eventually(condition, seconds=60):
    """Whether condition() holds within the time (a read that fails counts as not yet)."""
    deadline = time.time() + seconds
    while time.time() < deadline:
        try:
            if condition():
                return True
        except (OSError, RuntimeError, ValueError, KeyError):
            pass
        time.sleep(1)
    return False


def restart_api():
    """The API reconciles Keycloak when it starts (and every 5 minutes): a restart is the drill's reconcile."""
    compose("up", "-d", "--wait", "--wait-timeout", "180", "--force-recreate", "--no-deps", "api")


# ---------------------------------------------------------------- set-up
def setup():
    """The providers an operator adds by hand in Keycloak (two of kind google), then the API, whose reconcile at start
    pins them."""
    for alias in ("google", "google2"):
        ADMIN_API.call("POST", "/identity-provider/instances", {
            "alias": alias, "providerId": "google", "enabled": True, "displayName": alias,
            "config": {"clientId": "drill-" + alias, "clientSecret": secrets.token_hex(16)}})
    compose("up", "-d", "--wait", "--wait-timeout", "180", "api")  # --wait: until the API's readiness check passes


def pins():
    eventually(lambda: all(ADMIN_API.idp(a).get("firstBrokerLoginFlowAlias") == FIRST for a in ("google", "google2")))
    rep = ADMIN_API.idp("google")
    config = rep.get("config", {})
    got = (rep.get("firstBrokerLoginFlowAlias"), rep.get("postBrokerLoginFlowAlias"), rep.get("trustEmail"),
           config.get("syncMode"), config.get("claimFilterName"), config.get("claimFilterValue"))
    check("the API pinned the hand-added Google providers: flows, Trust Email, IMPORT, the email_verified claim",
          got == (FIRST, POST, True, "IMPORT", "email_verified", "true"), repr(got))


S = {}  # what one scenario leaves for the next: accounts, the organization, its provider


def owner_token():
    """olga: a password account the operator made (proven), owner of the organization Drill Co."""
    hops, end = sign_in(Browser(), None, [], type_password(PASSWORD, "olga@" + MAIL))
    return end["access_token"]


def invite_token(org, email):
    status, invites = api("GET", "/organizations/%s/invites" % org, owner_token())
    url = next(i["inviteUrl"] for i in invites if i["email"] == email)
    return urllib.parse.parse_qs(urllib.parse.urlsplit(url).query)["invite-token"][0]


# ---------------------------------------------------------------- scenarios
def new_person():
    email = "ann@" + MAIL
    hops, end = sign_in(Browser(), "google", [google("g-ann", email)])
    pages = keycloak_answers(hops)
    check("a new person signs in with Google and never gets a Keycloak page",
          end["end"] == "signed-in" and not pages, "%s, Keycloak answers that were no redirect: %s" % (end["end"], pages))
    user = ADMIN_API.user(email)
    check("the new account is proven and holds one link: (google, its sub)",
          user and user["emailVerified"] and ADMIN_API.links(user["id"]) == [("google", "g-ann")],
          repr(user and (user["emailVerified"], ADMIN_API.links(user["id"]))))
    status, row = api_user(end["access_token"])
    check("the API counts the new account's address as proven", status == 200 and bool(row.get("emailConfirmedAt")),
          "POST /user %s, emailConfirmedAt %s" % (status, isinstance(row, dict) and row.get("emailConfirmedAt")))
    S["ann"] = user["id"]


def invited_person():
    ADMIN_API.make_user("olga@" + MAIL, True)
    token = owner_token()
    api_user(token)
    status, org = api("POST", "/organizations", token, {"name": "Drill Co"})
    S["org"] = org["id"]
    for email in ("bea@" + MAIL, "pat@" + MAIL):
        api("POST", "/organizations/%s/member" % S["org"], token, {"email": email, "role": "MEMBER"})
    hops, end = sign_in(Browser(), "google", [google("g-bea", "bea@" + MAIL)])
    bea = end["access_token"]
    api_user(bea)
    status, mine = api("GET", "/organization-invites/mine", bea)
    accepted = api("POST", "/organization-invites/accept/" + invite_token(S["org"], "bea@" + MAIL), bea)[0]
    status, orgs = api("GET", "/organizations", bea)
    check("an invited address signs in with Google, sees its invitation and accepts it",
          len(mine) == 1 and accepted in (200, 202) and [o["id"] for o in orgs] == [S["org"]],
          "invitations %d, accept %s, organizations %s" % (len(mine), accepted, [o.get("id") for o in orgs]))


def second_provider():
    email = "ann@" + MAIL
    hops, end = sign_in(Browser(), "google2", [google("g2-ann", email)])
    links_at_page = ADMIN_API.links(S["ann"])
    check("a second provider with the same address stops on a re-authentication page and links nothing",
          end["end"] == "page" and "link your account" in end["text"] and links_at_page == [("google", "g-ann")],
          "%s %r, links %s" % (end["end"], end.get("text", "")[:80], links_at_page))
    hops, end = sign_in(Browser(), "google2", [google("g2-ann", email), google("g-ann", email)], press_provider("google"))
    check("after re-authenticating with its linked Google, the second provider ends on the same sub",
          end["end"] == "signed-in" and end["claims"]["sub"] == S["ann"]
          and ADMIN_API.links(S["ann"]) == [("google", "g-ann"), ("google2", "g2-ann")],
          "%s sub %s, links %s" % (end["end"], end.get("claims", {}).get("sub"), ADMIN_API.links(S["ann"])))


def other_external_id():
    email = "ann@" + MAIL
    before = ADMIN_API.count()
    hops, end = sign_in(Browser(), "google", [google("g-ann-2", email), google("g2-intruder", email)], press_provider("google2"))
    offered = [p for h, status, p in hops if status == 200 and p]
    check("another Google id with the same address is asked to re-authenticate, Google itself is not offered there",
          bool(offered) and offered[0].provider_link("google") is None and "link your account" in offered[0].text(),
          offered[0].text()[:100] if offered else end["end"])
    check("a re-authentication with an identity the account does not hold links nothing and makes no account",
          end["end"] != "signed-in" and ADMIN_API.links(S["ann"]) == [("google", "g-ann"), ("google2", "g2-ann")]
          and not ADMIN_API.linked("google", "g-ann-2") and not ADMIN_API.linked("google2", "g2-intruder")
          and ADMIN_API.count() == before, "%s, links %s" % (end["end"], ADMIN_API.links(S["ann"])))


def refused_identity(name, identity):
    before = ADMIN_API.count()
    hops, end = sign_in(Browser(), "google", [identity])
    check(name, end["end"] == "page" and end["status"] >= 400 and len(hops) < 10
          and ADMIN_API.count() == before and not ADMIN_API.linked("google", identity["sub"]),
          "%s %s after %d hops: %r; accounts %d -> %d" % (end["end"], end.get("status"), len(hops), end.get("text", "")[:90],
                                                           before, ADMIN_API.count()))


def no_address():
    refused_identity("an identity with no address ends on an error page: no loop, no account", google("g-noaddr", None))


def unverified_google():
    refused_identity("Google with email_verified false is refused: no account", google("g-unv", "unv@" + MAIL, False))


def password_account():
    email = "pat@" + MAIL
    pat = ADMIN_API.make_user(email, False)  # registered with a password, address never proven
    S["pat"] = pat
    hops, end = sign_in(Browser(), "google", [google("g-pat", email)], type_password("not-" + PASSWORD))
    check("Google with the address of a password account does not enter it without its password",
          end["end"] == "page" and "Invalid" in end["text"] and ADMIN_API.links(pat) == [],
          "%s %r, links %s" % (end["end"], end.get("text", "")[:80], ADMIN_API.links(pat)))
    hops, end = sign_in(Browser(), "google", [google("g-pat", email)], type_password(PASSWORD))
    user = ADMIN_API.user(email)
    status, row = api_user(end["access_token"]) if end["end"] == "signed-in" else (None, {})
    check("its holder links Google with the password and the account stays unproven (Keycloak and the API)",
          end["end"] == "signed-in" and ADMIN_API.links(pat) == [("google", "g-pat")] and user["emailVerified"] is False
          and status == 200 and not row.get("emailConfirmedAt"),
          "%s, links %s, emailVerified %s, POST /user %s emailConfirmedAt %s" % (
              end["end"], ADMIN_API.links(pat), user["emailVerified"], status, row.get("emailConfirmedAt")))
    token = end["access_token"]
    status, mine = api("GET", "/organization-invites/mine", token)
    accepted, answer = api("POST", "/organization-invites/accept/" + invite_token(S["org"], email), token)
    check("the unproven account sees no invitation and cannot accept the one sent to its address",
          status == 200 and mine == [] and accepted >= 400, "invitations %s, accept %s %s" % (mine, accepted, answer))


def address_is_fixed():
    email = "ann@" + MAIL
    hops, end = sign_in(Browser(), "google", [google("g-ann", "ann.moved@" + MAIL)])
    check("a later Google sign-in with another address leaves the account's address as it is (sync mode IMPORT)",
          end["end"] == "signed-in" and end["claims"]["email"] == email and ADMIN_API.user(email) is not None,
          "%s, token address %s" % (end["end"], end.get("claims", {}).get("email")))
    account = REALM + "/account/"
    browser = Browser()
    hops, end = sign_in(browser, "google", [google("g-ann", email)], client="account-console", redirect=account)
    headers = {"Authorization": "Bearer " + end["access_token"], "Content-Type": "application/json", "Accept": "application/json"}
    profile = json.loads(raw("GET", account, None, headers)[1])
    status, _ = raw("POST", account, json.dumps(dict(profile, email="ann.rest@" + MAIL)).encode(), headers)
    check("the account REST API cannot change the address", ADMIN_API.user(email) is not None
          and not ADMIN_API.users("ann.rest@" + MAIL), "POST account %s, address %s" % (status, ADMIN_API.call("GET", "/users/" + S["ann"])["email"]))
    hops, end = sign_in(browser, "google", [google("g-ann", email)], extra={"kc_action": "UPDATE_EMAIL"})
    shown = [p.text()[:80] for h, status, p in hops if p and p.form_with("email")]
    check("kc_action=UPDATE_EMAIL shows no form and changes nothing", end["end"] == "signed-in" and not shown
          and ADMIN_API.user(email) is not None, "%s, email forms %s" % (end["end"], shown))

    def other_name(page, state):
        f = page.form_with("firstName")
        if not f or state.get("sent"):
            return None
        state["sent"] = True
        return "POST", f["action"], dict(f["inputs"], firstName="Ann", lastName="Drill", email="ann.profile@" + MAIL)

    hops, end = sign_in(browser, "google", [google("g-ann", email)], other_name, extra={"kc_action": "UPDATE_PROFILE"})
    check("kc_action=UPDATE_PROFILE has no address field, and an address sent with it is ignored",
          end["end"] == "signed-in" and ADMIN_API.user(email) is not None and not ADMIN_API.users("ann.profile@" + MAIL),
          end["end"])


def console_link():
    """Keycloak lets every account link a provider to itself (manage-account is enough). The product offers it nowhere:
    the account console lists no provider that is not linked, and the action behind its button does nothing (#923)."""
    email = "pat@" + MAIL
    account = REALM + "/account/"
    browser = Browser()
    hops, end = sign_in(browser, None, [], type_password(PASSWORD, email), client="account-console", redirect=account)
    status, text = raw("GET", account + "linked-accounts?linked=false&first=0&max=100", None,
                       {"Authorization": "Bearer " + end["access_token"], "Accept": "application/json"})
    check("the account console offers no provider to link", status == 200 and json.loads(text) == [], "%s %s" % (status, text[:200]))
    before = ADMIN_API.links(S["pat"])
    # Keycloak's two older ways to start a link: the account REST API and the broker's link URL, asked as the client
    # that signed in, with the hash Keycloak wants.
    status, text = raw("GET", account + "linked-accounts/google2?redirectUri=" + urllib.parse.quote(account, safe=""), None,
                       {"Authorization": "Bearer " + end["access_token"], "Accept": "application/json"})
    nonce, session = secrets.token_hex(8), claims_of(end["access_token"])["sid"]
    proof = hashlib.sha256((nonce + session + "account-console" + "google2").encode()).digest()
    broker, location, _ = browser.fetch("GET", REALM + "/broker/google2/link?" + urllib.parse.urlencode(
        {"client_id": "account-console", "redirect_uri": account, "nonce": nonce,
         "hash": base64.urlsafe_b64encode(proof).rstrip(b"=").decode()}))
    check("Keycloak's older link addresses are closed", status >= 400 and broker >= 400, "REST %s %s, broker %s %s" % (
        status, text[:120], broker, location or ""))
    hops, end = sign_in(browser, None, [google("g2-someone", "someone@" + MAIL)], press_button("continue"),
                        client="account-console", redirect=account, extra={"kc_action": "idp_link:google2"})
    check("the account console's link action links nothing", ADMIN_API.links(S["pat"]) == before
          and not ADMIN_API.linked("google2", "g2-someone"), "%s, links %s" % (end["end"], ADMIN_API.links(S["pat"])))


def mcp_audience():
    """A token of the realm's MCP client is issued for /mcp; the console's is not, and the drill's API requires it."""
    def initialize(client, redirect):
        end = sign_in(Browser(), "google", [google("g-ann", "ann@" + MAIL)], client=client, redirect=redirect)[1]
        audience = claims_of(end["access_token"]).get("aud")
        status, _ = raw("POST", API[:-len("/api/v1")] + "/mcp", json.dumps(
            {"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": {}}).encode(),
            {"Authorization": "Bearer " + end["access_token"], "Content-Type": "application/json",
             "Accept": "application/json, text/event-stream"})
        return status, [audience] if isinstance(audience, str) else audience or []

    status, audience = initialize("proxcloud-mcp", "http://127.0.0.1:33418/callback")
    check("a sign-in with proxcloud-mcp gives a token for /mcp", status == 200 and "proxcloud-mcp" in audience,
          "%s, audience %s" % (status, audience))
    status, audience = initialize("proxcloud-ui", CALLBACK)
    check("control: the console's token is refused on /mcp", status == 401 and "proxcloud-mcp" not in audience,
          "%s, audience %s" % (status, audience))


def otp_after_social():
    email = "tom@" + MAIL
    sign_in(Browser(), "google", [google("g-tom", email)])
    user = ADMIN_API.user(email)
    ADMIN_API.call("PUT", "/users/" + user["id"], dict(user, requiredActions=["CONFIGURE_TOTP"]))
    key = {}

    def configure(page, state):
        f = page.form_with("totpSecret")
        if not f:
            return None
        key["secret"] = f["inputs"]["totpSecret"]
        return "POST", f["action"], dict(f["inputs"], totp=totp(key["secret"]), userLabel="drill")

    sign_in(Browser(), "google", [google("g-tom", email)], configure)
    next_window()
    right = totp(key["secret"])
    wrong = "%06d" % ((int(right) + 1) % 1000000)
    seen = []

    hops, end = sign_in(Browser(), "google", [google("g-tom", email)], chain(type_code(wrong, seen), type_code(right, seen)))
    check("an account with OTP is asked for it after a Google sign-in: a wrong code refused, the right one accepted",
          seen == [False, True] and end["end"] == "signed-in", "OTP pages %s (error shown), %s" % (seen, end["end"]))
    hops, end = sign_in(Browser(), "google", [google("g-ann", "ann@" + MAIL)])
    check("control: an account without OTP is not asked", end["end"] == "signed-in" and not keycloak_answers(hops),
          end["end"])


def another_user_in_the_session():
    """A browser signed in through Google that is asked to sign in again cannot come back as another account. A rule
    the product rests on, not a test for one CVE: it holds on Keycloak 26.8.2 too."""
    for how, hint, identities, act in (
            ("through Google", "google", [google("g-bea", "bea@" + MAIL)], None),
            ("with a password", None, [], type_password(PASSWORD, "olga@" + MAIL))):
        browser = Browser()
        first = sign_in(browser, "google", [google("g-ann", "ann@" + MAIL)])[1]
        end = sign_in(browser, hint, identities, act, extra={"prompt": "login"})[1]
        check("a browser signed in through Google: the login as another user %s is refused" % how,
              first["end"] == "signed-in" and first["claims"]["sub"] == S["ann"] and end["end"] == "page"
              and (end["status"] >= 400 or "Invalid" in end["text"]),
              "%s, then %s %s %r" % (first["end"], end["end"], end.get("status"), end.get("text", "")[:120]))
        after = sign_in(browser, None, [])[1]
        check("and the browser's session is still the first user's", after["end"] == "signed-in"
              and after["claims"]["sub"] == S["ann"], after["end"])


def verify_domain(org, domain):
    token = owner_token()
    claim = api("POST", "/organizations/%s/sso/domains" % org, token, {"domain": domain})[1]
    with open(DIR + "/dns/txt.json", "w") as txt:  # in place: the fake DNS reads the same file
        json.dump({claim["recordName"].rstrip(".").lower(): [claim["recordValue"]]}, txt)
    return api("POST", "/organizations/%s/sso/domains/%s/verify" % (org, domain), token)[1]


def make_old(user_id):
    """The reconcile leaves accounts younger than ten minutes alone: make this one an hour old."""
    sql("keycloak", "UPDATE user_entity SET created_timestamp = created_timestamp - 3600000 WHERE id = '%s'" % user_id)
    ADMIN_API.call("POST", "/clear-user-cache")


def org_rules():
    token = owner_token()
    verified = verify_domain(S["org"], ORG_DOMAIN)
    owner = ADMIN_API.user("olga@" + MAIL)["id"]
    S["sso"] = {
        "protocol": "oidc", "discoveryUrl": ORG_ISS + "/.well-known/openid-configuration", "clientId": "drill-org",
        "clientSecret": secrets.token_hex(16), "providerName": "Orgco SSO", "defaultRole": "MEMBER", "autoProvision": True,
        "trustEmail": True, "enabled": True, "enforceSso": True, "breakGlassSubs": [owner]}
    status, sso = api("PUT", "/organizations/%s/sso" % S["org"], token, S["sso"])
    if not check("the organization verifies %s and enforces its own provider" % ORG_DOMAIN,
                 status == 200 and verified.get("verified") is True and sso.get("enforceSso") is True, "%s %s" % (status, sso)):
        return
    config = ADMIN_API.idp(sso["alias"])["config"]
    check("Keycloak checks the signature of the provider's ID tokens with the keys it publishes",
          (config.get("validateSignature"), config.get("useJwksUrl"), config.get("jwksUrl")) == ("true", "true", ORG_ISS + "/oauth2/v3/certs"),
          repr({k: config.get(k) for k in ("validateSignature", "useJwksUrl", "jwksUrl")}))
    email = "otto@" + ORG_DOMAIN
    hops, end = sign_in(Browser(), "google", [google("g-otto", email)])
    status, answer = api_user(end["access_token"])
    check("Google with an address of the enforcing organization's domain is refused (sso_required)",
          status == 403 and "sso_required" in json.dumps(answer), "POST /user %s %s" % (status, answer))
    make_old(ADMIN_API.user(email)["id"])
    restart_api()
    check("the reconcile removes the account Google made there, which holds nothing",
          eventually(lambda: not ADMIN_API.users(email)), "")

    squat = "oscar@" + ORG_DOMAIN
    squatter = ADMIN_API.make_user(squat, False, "the-squatters-" + PASSWORD)
    pages = []

    def watch(page, state):
        pages.append(page.text()[:120])
        return press_button("submitAction", "linkAccount")(page, state)

    hops, end = sign_in(Browser(), sso["alias"], [{"sub": "o-oscar", "email": squat, "email_verified": True, "name": "Oscar"}], watch)
    mail = [t for t in pages + [end.get("text", "")] if "email" in t.lower() and ("sent" in t.lower() or "verify" in t.lower())]
    # The stock flow would first show "Account already exists" with Review profile and Add to existing account.
    confirm = [t for t in pages if "already exists" in t.lower() or "review profile" in t.lower()]
    flow = ADMIN_API.idp(sso["alias"]).get("firstBrokerLoginFlowAlias")
    check("a squatted address and the organization's first sign-in (product flow): no link by mail, no confirm page, "
          "only the squatter's password",
          flow == FIRST and end["end"] == "page" and "link your account" in end["text"] and end["text"].count("Password")
          and not mail and not confirm and ADMIN_API.links(squatter) == []
          and not ADMIN_API.linked(sso["alias"], "o-oscar") and not ADMIN_API.call("GET", "")["smtpServer"],
          "flow %r, pages %s, end %r, links %s" % (flow, pages, end.get("text", "")[:80], ADMIN_API.links(squatter)))


def org_source_is_fixed():
    """An organization's provider keeps the server its accounts were linked to. Removed and added again, it has no links,
    and an account is linked to the new one only after a sign-in to that account."""
    path, email = "/organizations/%s/sso" % S["org"], "opal@" + ORG_DOMAIN
    other = dict(S["sso"], discoveryUrl=ORG_ISS + "/b/.well-known/openid-configuration")
    identity = {"sub": "o-opal", "email": email, "email_verified": True, "name": "Opal"}
    opal = ADMIN_API.make_user(email, True)
    old = api("GET", path, owner_token())[1]["alias"]
    hops, end = sign_in(Browser(), old, [identity], type_password(PASSWORD))
    check("control: an account is linked to the organization's provider after its password",
          end["end"] == "signed-in" and ADMIN_API.links(opal) == [(old, "o-opal")], "%s %s" % (end["end"], ADMIN_API.links(opal)))

    status, answer = api("PUT", path, owner_token(), other)
    issuer = ADMIN_API.idp(old)["config"].get("issuer")
    check("another metadata URL is refused and changes nothing in Keycloak", status == 409 and issuer == ORG_ISS,
          "%s %s, issuer %s" % (status, answer, issuer))
    status, answer = api("PUT", path, owner_token(), dict(S["sso"], clientSecret=secrets.token_hex(16)))
    hops, end = sign_in(Browser(), old, [identity])
    check("a new client secret is saved and the account still signs in", status == 200 and end["end"] == "signed-in"
          and end["claims"]["sub"] == opal, "%s %s" % (status, end["end"]))

    status, answer = api("DELETE", path, owner_token())
    check("removing the provider removes its links", status == 200 and ADMIN_API.links(opal) == [],
          "%s %s, links %s" % (status, answer, ADMIN_API.links(opal)))
    status, answer = api("PUT", path, owner_token(), other)
    new = answer.get("alias")
    check("added again with another issuer it has a new alias", status == 200 and new != old
          and ADMIN_API.idp(new)["config"].get("issuer") == ORG_ISS + "/b", "%s %s" % (status, answer))
    hops, end = sign_in(Browser(), new, [identity])
    check("the same person at the new provider, address trusted: Keycloak asks for the account's password and links nothing",
          end["end"] == "page" and end["text"].count("Password") and ADMIN_API.links(opal) == []
          and not ADMIN_API.linked(new, "o-opal"), "%r, links %s" % (end.get("text", end["end"])[:80], ADMIN_API.links(opal)))
    hops, end = sign_in(Browser(), new, [identity], type_password(PASSWORD))
    check("after the password the account is linked to the new provider", end["end"] == "signed-in"
          and end["claims"]["sub"] == opal and ADMIN_API.links(opal) == [(new, "o-opal")], "%s %s" % (end["end"], ADMIN_API.links(opal)))


def saml_signatures():
    """Keycloak checks who signed the answers of every organization's SAML provider. An unsigned answer without a
    sign-in behind it tells: with the check on, Keycloak names the signature; with it off, it goes on to the sign-in."""
    token = owner_token()
    org = api("POST", "/organizations", token, {"name": "Drill SAML"})[1]["id"]
    path = "/organizations/%s/sso" % org
    alias = api("GET", path, token)[1]["alias"]
    instance = "/identity-provider/instances/" + alias

    def save(certificates):
        return api("PUT", path, owner_token(), {"protocol": "saml", "discoveryUrl": ORG_ISS + "/saml/" + certificates,
                                                "providerName": "Drill SAML", "defaultRole": "MEMBER", "enabled": True})

    def config():
        rep = ADMIN_API.call("GET", instance, ok=None)
        return rep.get("config", {})

    def state():
        c = config()
        return c.get("validateSignature"), len([x for x in c.get("signingCertificate", "").split(",") if x])

    def unsigned(extra=None):
        endpoint = REALM + "/broker/" + alias + "/endpoint"
        answer = ('<samlp:Response xmlns:samlp="urn:oasis:names:tc:SAML:2.0:protocol" ID="_drill" Version="2.0" IssueInstant="%s" '
                  'Destination="%s"><samlp:Status><samlp:StatusCode Value="urn:oasis:names:tc:SAML:2.0:status:Success"/>'
                  '</samlp:Status></samlp:Response>' % (time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()), endpoint))
        deflate = zlib.compressobj(9, zlib.DEFLATED, -15)
        query = {"SAMLResponse": base64.b64encode(deflate.compress(answer.encode()) + deflate.flush()).decode()}
        status, text = raw("GET", endpoint + "?" + urllib.parse.urlencode(dict(query, **(extra or {}))))
        return Page(text).text()

    wrong = {"SigAlg": "http://www.w3.org/2001/04/xmldsig-more#rsa-sha256", "Signature": base64.b64encode(b"x" * 256).decode()}

    def refuses():
        texts = [unsigned(), unsigned(wrong)]
        return all("invalid signature" in t.lower() for t in texts), " | ".join(t[:120] for t in texts)

    for certificates in ("none", "encryption"):
        status, answer = save(certificates)
        check("SAML metadata without a signing certificate (%s) is refused and makes nothing" % certificates,
              status == 400 and "signing certificate" in str(answer) and not config(),
              "%s %s, Keycloak has (validateSignature, certificates) %s, answers %s" % (status, str(answer)[:160], state(), refuses()[1]))
        if status == 200:
            api("DELETE", path, owner_token())
            alias = api("GET", path, owner_token())[1]["alias"]
            instance = "/identity-provider/instances/" + alias
    for certificates, count in (("signing/signing/encryption", 2), ("any", 1)):
        status, answer = save(certificates)
        ok, texts = refuses()
        check("SAML metadata with %s: saved, and Keycloak refuses an answer without a signature or with a wrong one" % certificates,
              status == 200 and state() == ("true", count) and ok, "%s %s %s" % (status, state(), texts))
        api("DELETE", path, owner_token())
        alias = api("GET", path, owner_token())[1]["alias"]
        instance = "/identity-provider/instances/" + alias

    save("signing")
    for name, drop in (("with its certificate", ()), ("without a certificate", ("signingCertificate",))):
        rep = ADMIN_API.call("GET", instance)
        rep["config"]["validateSignature"] = "false"
        for key in drop:
            del rep["config"][key]
        ADMIN_API.call("PUT", instance, rep)
        off, before = refuses()
        restart_api()
        on = eventually(lambda: state()[0] == "true")
        ok, after = refuses()
        check("an existing SAML provider %s that does not check signatures: the reconcile turns the check on" % name,
              not off and on and ok, "%s; before %s; after %s" % (state(), before, after))
    log = subprocess.run(COMPOSE + ["logs", "--no-color", "api"], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True).stdout
    check("and the API's log names the provider without a certificate",
          any(alias in line and "no signing certificate" in line for line in log.splitlines()))
    api("DELETE", path, owner_token())


# ---------------------------------------------------------------- guests of other Microsoft tenants
TENANT, TENANT2, HOME = ("7e4a0000-0000-4000-8000-00000000000%s" % n for n in "123")  # the organization's, another one, the guests'
PERSONAL = "9188040d-6c67-4c5b-b112-36a304b66dad"  # Microsoft's tenant of personal accounts
GUEST_MAIL, OWN_DOMAIN = "partner.test", "guestco.test"


def entra(name, domain=GUEST_MAIL, **claims):
    """What the organization's tenant says about a guest at a sign-in; a claim given as None is left out."""
    address = "%s@%s" % (name, domain)
    identity = dict({"sub": "e-" + name, "email": address, "name": "Drill " + name, "tid": TENANT, "xms_edov": True,
                     "oid": str(uuid.uuid5(uuid.NAMESPACE_URL, name)), "idp": "https://sts.windows.net/%s/" % HOME}, **claims)
    return {k: v for k, v in identity.items() if v is not None}


def verdict(status, answer):
    """(status, "") of an API answer, or (status, message) of a refusal. An answer in another form than the API's, such as
    a page, never looks like either."""
    if not isinstance(answer, dict):
        return status, "no answer of the API: %r" % (answer,)
    if status < 400:
        return status, ""
    errors = answer.get("errors")
    return status, errors["message"] if isinstance(errors, dict) and isinstance(errors.get("message"), str) else "no error envelope: %r" % (answer,)


def verdicts():
    """verdict takes only the API's own refusal: nothing nested, and no page that holds the code."""
    code = "sso_guest_not_proven"
    got = [verdict(403, unwrap(403, text)) == (403, code) for text in (
        json.dumps({"errors": {"message": code}}), json.dumps({"data": {"errors": {"message": code}}}),
        json.dumps({"errors": {"message": code + "."}}), json.dumps({"message": code}), "<html>%s</html>" % code)]
    check("control: a refusal counts only in the API's own error envelope", got == [True, False, False, False, False], repr(got))


def session(hint, identities, act=None):
    """A sign-in in a new browser: the access token ("" when it ended anywhere else) and its end."""
    end = sign_in(Browser(), hint, identities, act)[1]
    return end.get("access_token", ""), end


def first_request(token):
    return verdict(*api_user(token)) if token else (0, "no session")


def row_of(user_id):
    """The account's row, None when there is none."""
    doc = sql("proxcloud", "SELECT doc FROM users WHERE doc->>'sub' = '%s'" % user_id)
    return json.loads(doc) if doc else None


def invite(org, address):
    status, answer = api("POST", "/organizations/%s/member" % org, owner_token(), {"email": address, "role": "MEMBER"})
    if status >= 300:
        raise RuntimeError("invite: %s %s" % (status, answer))
    return invite_token(org, address)


def member_of(org, user_id):
    return next((m for m in api("GET", "/organizations/%s/members" % org, owner_token())[1] if m["sub"] == user_id), None)


def refusals(org, token):
    """The refused sign-ins of the organization's audit log: (account, code, detail, address) each."""
    events = api("GET", "/organizations/%s/audit?action=sso.login_refused&limit=200" % org, token)[1]
    return [(e["actor"]["id"], e["errorMessage"], e["resourceMetadata"].get("detail", ""), e["resourceMetadata"]["email"]) for e in events]


def set_password(user_id, password=PASSWORD):
    ADMIN_API.call("PUT", "/users/%s/reset-password" % user_id, {"type": "password", "value": password, "temporary": False})


def guests():
    """Guests of other Microsoft tenants, from the setting to the removal of the provider, each step with its control."""
    verdicts()
    org = api("POST", "/organizations", owner_token(), {"name": "Drill Guests"})[1]["id"]
    path, read = "/organizations/%s/sso" % org, "/organizations/" + org
    verify_domain(org, OWN_DOMAIN)
    setting = {"protocol": "oidc", "discoveryUrl": "%s/%s/v2.0/.well-known/openid-configuration" % (ORG_ISS, TENANT),
               "clientId": "drill-guests", "clientSecret": secrets.token_hex(16), "providerName": "Guestco SSO",
               "defaultRole": "MEMBER", "trustEmail": True, "enabled": True}

    def save(**changes):
        status, answer = api("PUT", path, owner_token(), dict(setting, **changes))
        if status != 200:
            raise RuntimeError("save: %s %s" % (status, answer))
        return answer

    # 1. Off, as every provider starts.
    gus = entra("gus")
    saved = save()
    alias = saved["alias"]
    invitation = invite(org, gus["email"])
    token, end = session(alias, [gus])
    gus_id = claims_of(token)["sub"]
    got = first_request(token)
    check("guests are off at first: an invited guest is refused and gets no account",
          saved["guestAccess"] == "" and saved["guestsPossible"] is True and got == (403, "sso_domain_not_allowed")
          and row_of(gus_id) is None and not [c for c in claims_of(token) if c.startswith("entra_")],
          "guestAccess %r, guestsPossible %s, %s" % (saved["guestAccess"], saved["guestsPossible"], got))

    # Somebody refused then has no claim of Entra, and with Trust email an address that Keycloak calls verified. Once with a
    # provider from before accounts were marked: no mapper for the mark, no mark, and nothing in the provider's row.
    def by_password(name):
        return session(None, [], type_password(PASSWORD, "%s@%s" % (name, GUEST_MAIL)))[0]

    def mark(user_id):
        return ADMIN_API.call("GET", "/users/" + user_id).get("attributes", {}).get("sso_origin")

    def turned_away(name):
        user_id = claims_of(session(alias, [entra(name)])[0])["sub"]
        set_password(user_id)
        return user_id

    def kept_out(name, user_id):
        token = by_password(name)
        return claims_of(token)["email_verified"] is True and first_request(token) == (403, "sso_idp_mismatch") and row_of(user_id) is None

    unseen = {"olaf": turned_away("olaf")}
    out = kept_out("olaf", unseen["olaf"])
    check("somebody refused while guests are off gets no account with a password", out and mark(unseen["olaf"]) == [alias],
          "refused %s, mark %s" % (out, mark(unseen["olaf"])))
    mappers = "/identity-provider/instances/%s/mappers" % alias
    ADMIN_API.call("DELETE", mappers + "/" + next(m["id"] for m in ADMIN_API.call("GET", mappers) if m["name"] == "sso_origin"))
    sql("proxcloud", "UPDATE org_identity_provider SET doc = doc - 'marksAccounts' WHERE doc->>'alias' = '%s'" % alias)
    old = ADMIN_API.idp(alias)
    ADMIN_API.call("PUT", "/identity-provider/instances/" + alias, dict(old, config=dict(old["config"], syncMode="FORCE")))
    unseen["otto"] = turned_away("otto")
    unmarked, out = mark(unseen["otto"]), kept_out("otto", unseen["otto"])
    restart_api()
    marked = eventually(lambda: mark(unseen["otto"]) == [alias] and sql(
        "proxcloud", "SELECT doc->>'marksAccounts' FROM org_identity_provider WHERE doc->>'alias' = '%s'" % alias) == "true")
    check("nor with a provider from before the mark, which the reconcile sets", unmarked is None and out and marked
          and kept_out("otto", unseen["otto"]), "mark %s, refused %s, marked later %s" % (unmarked, out, marked))
    was, now = old["config"]["syncMode"], ADMIN_API.idp(alias)["config"]["syncMode"]
    check("a provider is set up not to change the address of an account, and the reconcile sets an older one that did",
          (was, now) == ("IMPORT", "IMPORT"), "new %s, older one after the reconcile %s" % (was, now))
    ivan = ADMIN_API.make_user("ivan@" + GUEST_MAIL, True)
    token = session(alias, [entra("ivan")], type_password(PASSWORD))[0]
    got = first_request(token)
    check("control: an account that was there before the provider's sign-in was linked to it gets no mark",
          got == (403, "sso_domain_not_allowed") and ADMIN_API.links(ivan) == [(alias, "e-ivan")] and mark(ivan) is None and row_of(ivan) is None,
          "%s, mark %s" % (got, mark(ivan)))

    # Later the provider sends somebody else's address for an account it is linked to.
    ADMIN_API.make_user("anna@" + GUEST_MAIL, False)
    save(trustEmail=False)
    turned_away("bert")
    # What a save leaves in Keycloak that the database then refuses: Trust email on and the mark of a provider that vouches.
    rep = next(m for m in ADMIN_API.call("GET", mappers) if m["name"] == "sso_origin")
    ADMIN_API.call("PUT", mappers + "/" + rep["id"], dict(rep, config=dict(rep["config"], **{"attribute.value": alias})))
    ADMIN_API.call("PUT", "/identity-provider/instances/" + alias, dict(ADMIN_API.idp(alias), trustEmail=True))

    def vouches():
        value = next(m["config"]["attribute.value"] for m in ADMIN_API.call("GET", mappers) if m["name"] == "sso_origin")
        return ADMIN_API.idp(alias)["trustEmail"], value

    left = vouches()
    restart_api()
    back = eventually(lambda: vouches() == (False, "unproven"))
    beth = turned_away("beth")
    ADMIN_API.call("PUT", "/users/" + beth, dict(ADMIN_API.call("GET", "/users/" + beth), emailVerified=True))  # by the mail's link
    got = first_request(by_password("beth"))
    check("the reconcile takes Trust email of a refused save back, and a later account whose address is confirmed by mail gets in",
          left == (True, alias) and back and mark(beth) == ["unproven"] and got == (200, ""),
          "%s, then %s, mark %s, POST /user %s" % (left, vouches(), mark(beth), got))
    save()
    ADMIN_API.make_user("cleo@" + GUEST_MAIL, False)
    first_request(by_password("cleo"))
    for name, what in (("anna", "a password account"), ("bert", "an account the provider made before Trust email was on"),
                       ("cleo", "a password account that has been used here")):
        foreign = name + "@bank.test"
        accept = "/organization-invites/accept/" + invite(S["org"], foreign)
        user_id = claims_of(session(alias, [entra(name)], type_password(PASSWORD))[0])["sub"]
        session(alias, [entra(name, email=foreign)])
        linked, rep = ADMIN_API.links(user_id), ADMIN_API.call("GET", "/users/" + user_id)
        token = session(None, [], type_password(PASSWORD, rep["email"]))[0]
        got = first_request(token), api("POST", accept, token)[0], bool((row_of(user_id) or {}).get("emailConfirmedAt"))
        check("the provider cannot move %s to somebody else's address, nor confirm the one it has" % what,
              linked == [(alias, "e-" + name)] and (rep["email"], rep["emailVerified"]) == ("%s@%s" % (name, GUEST_MAIL), False)
              and got == ((200, ""), 403, False),
              "%s %s, emailVerified %s, POST /user, accept, confirmed: %s" % (linked, rep["email"], rep["emailVerified"], got))

    # 2. The claims arrive in the access token only.
    saved = save(guestAccess="invited")
    token, end = session(alias, [gus])
    want = {"entra_tid": TENANT, "entra_oid": gus["oid"], "entra_idp": gus["idp"], "entra_email": gus["email"], "entra_edov": "true"}
    carried = {k: v for k, v in claims_of(token).items() if k.startswith("entra_")}
    check("with guests on, the access token has the five claims of Entra and the ID token has none",
          saved["guestSignInPath"] == "/sso/" + alias and carried == want and not [c for c in end["claims"] if c.startswith("entra_")],
          "%s, ID token %s" % (carried, sorted(end["claims"])))

    # 3. The first sign-in.
    found = [api("POST", "/auth/sso/discover", None, body)[1] for body in (
        {"invitation": invitation}, {"provider": alias}, {"invitation": secrets.token_urlsafe(32)}, {"email": gus["email"]})]
    check("the invitation and the sign-in address find the provider; an unknown invitation and the guest's address do not",
          [f.get("alias") for f in found] == [alias, alias, None, None] and not found[2]["found"] and not found[3]["found"], repr(found))
    got, mine = first_request(token), api("GET", "/organization-invites/mine", token)[1]
    before = member_of(org, gus_id)
    accepted = api("POST", "/organization-invites/accept/" + invitation, token)[0]
    member = member_of(org, gus_id) or {}
    check("an invited guest gets in, sees the invitation, and is a member marked as a guest after accepting it",
          got == (200, "") and len(mine) == 1 and before is None and accepted == 202 and member.get("guest") == {"homeTenantId": HOME},
          "POST /user %s, invitations %d, accept %s, member %s" % (got, len(mine), accepted, member))

    refused, owner = {}, owner_token()
    for name, why, claims, inviter, code, detail in (
            ("nora", "not invited", {}, None, "sso_guest_not_invited", ""),
            ("nils", "invited by another organization", {}, S["org"], "sso_guest_not_invited", ""),
            ("nick", "without xms_edov", {"xms_edov": None}, org, "sso_guest_not_proven", "address"),
            ("nina", "the invited address in the ID token, another one in UserInfo",
             {"_userinfo": {"email": "nina.graph@" + GUEST_MAIL}}, org, "sso_guest_not_proven", "address"),
            ("nele", "the invited address in UserInfo, another one in the ID token",
             {"email": "nele.token@" + GUEST_MAIL, "_userinfo": {"email": "nele@" + GUEST_MAIL}}, org, "sso_guest_not_proven", "address"),
            ("noel", "another tenant", {"tid": TENANT2}, org, "sso_guest_not_proven", "tenant"),
            ("nadia", "a personal account", {"idp": "https://sts.windows.net/%s/" % PERSONAL}, org, "sso_guest_not_proven", "home")):
        if inviter:
            invite(inviter, "%s@%s" % (name, GUEST_MAIL))
        token, end = session(alias, [entra(name, **claims)])
        got = first_request(token)
        refused[name] = claims_of(token)["sub"] if token else ""
        # The organization's audit log says which proof is missing, and no unproven address; the browser gets the code alone.
        want = (refused[name], code, detail, "")
        logged = eventually(lambda: want in refusals(org, owner), 15)
        check("control: %s is refused (%s %s) and gets no account" % (why, code, detail),
              got == (403, code) and logged and row_of(refused[name]) is None, "%s %s, audited %s" % (end["end"], got, logged))

    # 4. Later sign-ins are bound to the object, not to the proof of the address.
    token, end = session(alias, [entra("gus", xms_edov=None)])
    got, attributes = first_request(token), ADMIN_API.call("GET", "/users/" + gus_id).get("attributes", {})
    check("the second sign-in needs no xms_edov, and the one of before is gone from Keycloak",
          got == (200, "") and not any(attributes.get("entra_edov", [])) and attributes.get("entra_oid") == [gus["oid"]], "%s %s" % (got, attributes))
    token, end = session(alias, [entra("gus", oid=str(uuid.uuid4()))])
    got = first_request(token)
    check("control: another object behind the same link is refused", claims_of(token)["sub"] == gus_id and got == (403, "sso_idp_mismatch"), repr(got))

    # 5. An address that has an account already.
    paul = ADMIN_API.make_user("paul@" + GUEST_MAIL, True)
    before = first_request(session(None, [], type_password(PASSWORD, "paul@" + GUEST_MAIL))[0])
    invite(org, "paul@" + GUEST_MAIL)
    token, end = session(alias, [entra("paul")])
    check("a guest whose address has an account is asked for its password", before == (200, "") and end["end"] == "page"
          and "link your account" in end["text"] and ADMIN_API.links(paul) == [], "%s, %r" % (before, end.get("text", end["end"])[:80]))
    token, end = session(alias, [entra("paul")], type_password(PASSWORD))
    got, again = first_request(token), first_request(session(None, [], type_password(PASSWORD, "paul@" + GUEST_MAIL))[0])
    check("after it the sign-in as a guest is refused, and the password still signs in to the account",
          got == (403, "sso_guest_has_account") and again == (200, "") and "guest" not in row_of(paul), "%s, password %s" % (got, again))

    # 6. Other ways in.
    foreign = invite(S["org"], gus["email"])
    take = "/organization-invites/accept/" + foreign
    token, end = session(alias, [gus])
    first_request(token)
    status, answer = api("POST", take, token)
    listed = [i.get("organizationId") for i in api("GET", "/organization-invites/mine", token)[1]]
    check("a guest cannot take another organization's invitation to the same address", verdict(status, answer) == (403, "You are signed in as a "
          "guest of another organization. Ask the organization that invited you to invite another address.") and listed == [] and member_of(S["org"], gus_id) is None,
          "%s %s, listed %s" % (status, answer, listed))
    set_password(gus_id)
    password = by_password("gus")
    got = [verdict(*api("GET", read, password)), verdict(*api("POST", take, password))] if password else []
    check("a guest who set a password is refused with it, for the organization and for that invitation",
          got == [(403, "sso_idp_mismatch")] * 2, repr(got))
    token = session(alias, [gus])[0]
    got = verdict(*api("GET", read, token))
    check("control: the session through the provider still works", got == (200, ""), repr(got))
    set_password(refused["nora"])
    got = first_request(session(None, [], type_password(PASSWORD, "nora@" + GUEST_MAIL))[0])
    check("a guest who was not let in gets no account with a password either",
          got == (403, "sso_idp_mismatch") and row_of(refused["nora"]) is None, repr(got))

    # 7. The sweep at the API's start leaves somebody in the middle of the first sign-in alone.
    old, young = refused["nick"], refused["noel"]
    make_old(old)
    restart_api()
    swept = eventually(lambda: ADMIN_API.call("GET", "/users/" + old, ok=None).get("error"))
    check("a refused guest's Keycloak account survives a restart of the API; the control is one older than ten minutes, which goes",
          swept and ADMIN_API.call("GET", "/users/" + young, ok=None).get("id") == young, "older one gone: %s" % swept)

    # 8. Every guest of the tenant.
    save(guestAccess="all", autoProvision=True)
    own = entra("ines", OWN_DOMAIN, idp=None, xms_edov=None)
    ines = claims_of(session(alias, [own], None)[0])["sub"]
    first_request(session(alias, [own])[0])
    gina = entra("gina")
    token = session(alias, [gina])[0]
    gina_id, got = claims_of(token)["sub"], first_request(token)
    made, key = api("POST", "/user/api-keys", token, {"description": "drill"})
    member, colleague = member_of(org, gina_id) or {}, member_of(org, ines) or {}
    check("with every guest allowed, one without an invitation is a member at once and makes an API token",
          got == (200, "") and member.get("guest") == {"homeTenantId": HOME} and made == 200 and "guest" not in colleague and colleague,
          "%s, member %s, token %s; the organization's own person %s" % (got, member, made, colleague))
    key = key["token"]
    set_password(gina_id)

    def ways():
        """Her session through the provider, a password session, the API token."""
        password = session(None, [], type_password(PASSWORD, gina["email"]))[0]
        return [verdict(*api("GET", read, t)) for t in (token, password, key)]

    mismatch, domain = (403, "sso_idp_mismatch"), (403, "sso_domain_not_allowed")
    on = ways()
    save(guestAccess="", autoProvision=True)
    off = ways()
    save(guestAccess="all", autoProvision=True)
    back = ways()
    check("turning guests off refuses the session, the password and the API token; on again, all but the password work",
          on == back == [(200, ""), mismatch, (200, "")] and off == [domain, mismatch, domain], "on %s, off %s, on again %s" % (on, off, back))

    # 9. The provider goes.
    was = ADMIN_API.call("GET", "/users/" + gina_id)["emailVerified"]
    unseen["nora"] = refused["nora"]  # with the claims of Entra, olaf and otto without
    taken = {n: "/organization-invites/accept/" + invite(S["org"], "%s@%s" % (n, GUEST_MAIL)) for n in unseen}
    before = {n: by_password(n) for n in unseen}
    was_out = {n: first_request(t) == (403, "sso_idp_mismatch") and claims_of(t)["email_verified"] is True for n, t in before.items()}
    status, answer = api("DELETE", path, owner_token())
    after = [verdict(*api("GET", read, t)) for t in (token, key)]
    row, rep = row_of(gina_id), ADMIN_API.call("GET", "/users/" + gina_id)
    check("removing the provider ends the guests' sessions and tokens, their membership and the proof of their address",
          status == 200 and after[0] == (403, "sso_idp_disabled") and after[1][0] == 401 and not member_of(org, gina_id)
          and not member_of(org, gus_id) and was is True and rep["emailVerified"] is False
          and not {"guest", "ssoAlias", "emailConfirmedAt"} & row.keys(),
          "%s, session and token %s, emailVerified %s -> %s, row %s" % (status, after, was, rep["emailVerified"], sorted(row)))
    check("control: the organization's own person keeps the membership", bool(member_of(org, ines)))
    password = session(None, [], type_password(PASSWORD, gina["email"]))[0]
    got, seen, orgs = first_request(password), verdict(*api("GET", read, password)), api("GET", "/organizations", password)[1]
    check("the password opens an ordinary account that sees nothing of the organization and proves no address",
          got == (200, "") and seen[0] in (403, 404) and orgs == [] and not row_of(gina_id).get("emailConfirmedAt"),
          "%s, organization %s, list %s" % (got, seen, orgs))

    # Whoever was refused before has the address in Keycloak as the provider gave it, and a session that still says so.
    unproven = ((200, ""), (403, "Verify your email address before accepting an invitation"), None)
    for n, user_id in unseen.items():
        asked = [(first_request(t), verdict(*api("POST", taken[n], t)), (row_of(user_id) or {"emailConfirmedAt": "no row"}).get("emailConfirmedAt"))
                 for t in (before[n], by_password(n))]
        check("%s, refused before, gets an ordinary account by password then, whose address is not confirmed: not with the session of "
              "before the removal and not with a new one" % n,
              was_out[n] and asked == [unproven] * 2 and ADMIN_API.call("GET", "/users/" + user_id)["emailVerified"] is False,
              "refused before %s, after %s" % (was_out[n], asked))
    got = first_request(by_password("ivan"))
    check("control: the account that had proven its address itself opens with it confirmed", got == (200, "")
          and bool(row_of(ivan).get("emailConfirmedAt")) and ADMIN_API.call("GET", "/users/" + ivan)["emailVerified"] is True, repr(got))
    check("control: an account of its own behind the same provider keeps its confirmed address",
          first_request(session(None, [], type_password(PASSWORD, "paul@" + GUEST_MAIL))[0]) == (200, "")
          and row_of(paul).get("emailConfirmedAt") and ADMIN_API.call("GET", "/users/" + paul)["emailVerified"] is True)

    # 10. And comes back.
    new = save(guestAccess="all", autoProvision=True)["alias"]
    token, end = session(new, [gina])
    asked = end["end"] == "page" and "link your account" in end["text"]
    got = first_request(session(new, [gina], type_password(PASSWORD))[0])
    check("added again on the same tenant, a former guest is asked for the password and is no guest any more",
          new != alias and asked and got == (403, "sso_guest_has_account") and not member_of(org, gina_id), "%r, %s" % (end.get("text", end["end"])[:80], got))


def verify_email_rule():
    ADMIN_API.call("PUT", "", {"verifyEmail": True})
    ADMIN_API.call("POST", "/identity-provider/instances", {
        "alias": "github", "providerId": "github", "enabled": True, "config": {"clientId": "drill-github", "clientSecret": "x"}})
    restart_api()
    off = eventually(lambda: ADMIN_API.idp("github")["enabled"] is False)
    check("a provider that does not prove the address cannot stay on while Verify email is on",
          off and ADMIN_API.idp("google")["enabled"] is True, "github on %s, google (control) on %s" % (
              ADMIN_API.idp("github")["enabled"], ADMIN_API.idp("google")["enabled"]))
    ADMIN_API.call("PUT", "", {"verifyEmail": False})


def sql(database, statement):
    return subprocess.run(COMPOSE + ["exec", "-T", "postgres", "psql", "-U", "proxcloud", "-d", database, "-v", "ON_ERROR_STOP=1", "-qtAc", statement],
                          check=True, capture_output=True, text=True).stdout.strip()


def realm_mail():
    """The customer realm's mail server and whether "Forgot password?" is on. The password from Keycloak's database:
    its admin API masks it."""
    realm = ADMIN_API.call("GET", "")
    smtp = realm["smtpServer"]
    if "password" in smtp:
        smtp["password"] = sql("keycloak", "SELECT s.value FROM realm_smtp_config s JOIN realm r ON r.id = s.realm_id "
                                           "WHERE r.name = 'clients' AND s.name = 'password'")
    return smtp, realm["resetPasswordAllowed"]


def forgot_link():
    verifier, challenge = pkce()
    browser = Browser()
    url = authorize_url("proxcloud-ui", CALLBACK, challenge)
    page = Page(browser.fetch("GET", url)[2])
    return browser, next((urllib.parse.urljoin(url, l["href"]) for l in page.links if "reset-credentials" in l.get("href", "")), None)


def ask_reset(who):
    """Ask for a reset on the sign-in page: the browser, and the link of the mail (None: no mail within 30 seconds)."""
    old = set(glob.glob(DIR + "/mail/*.eml"))
    browser, link = forgot_link()
    form_page = Page(browser.fetch("GET", link)[2]).form_with("username")
    browser.fetch("POST", urllib.parse.urljoin(link, form_page["action"]), {"username": who})
    eventually(lambda: set(glob.glob(DIR + "/mail/*.eml")) - old, 30)
    mails = [mailparser.message_from_bytes(open(f, "rb").read(), policy=mailparser.policy.default)
             for f in set(glob.glob(DIR + "/mail/*.eml")) - old]
    urls = [w for m in mails for w in m.get_body(("plain",)).get_content().split() if "/login-actions/action-token" in w]
    check("the reset mail arrives from the portal's sender", len(mails) == 1 and mails[0]["To"] == who and len(urls) == 1
          and mails[0]["From"] == "Drill Cloud <no-reply@drill.test>", repr([(m["From"], m["To"], m["Subject"]) for m in mails]))
    return browser, urls[0] if urls else REALM


def choose_password(password):
    def act(page, state):
        f = page.form_with("password-new")
        if not f or state.get("chosen"):
            return None
        state["chosen"] = True
        return "POST", f["action"], dict(f["inputs"], **{"password-new": password, "password-confirm": password})
    return act


def reset_with_otp():
    """An account with a one-time code: the mail alone sets no password and no new code."""
    who, key, new_password = "omar@" + MAIL, "drill-omar-secret-20", secrets.token_urlsafe(18)
    ADMIN_API.call("POST", "/users", {"username": who, "email": who, "emailVerified": True, "enabled": True, "credentials": [
        {"type": "password", "value": PASSWORD, "temporary": False},
        {"type": "otp", "secretData": json.dumps({"value": key}), "credentialData": json.dumps(
            {"subType": "totp", "digits": 6, "counter": 0, "period": 30, "algorithm": "HmacSHA1"})}]})
    user_id = ADMIN_API.user(who)["id"]

    def codes():
        return [c["id"] for c in ADMIN_API.call("GET", "/users/%s/credentials" % user_id) if c["type"] == "otp"]

    before, link = codes(), ask_reset(who)[1]
    right = totp(key)
    wrong = "%06d" % ((int(right) + 1) % 1000000)
    # In another browser than the one that asked, as a mail is often opened.
    hops, end = follow(Browser(), link, [], chain(type_code(wrong), type_code(right), choose_password(new_password)))
    forms = [n for _, _, p in hops if p for n in ("otp", "totpSecret", "password-new") if p.form_with(n)]
    check("a reset of an account with OTP asks for its code before the new password: a wrong one refused, no new one set up",
          forms == ["otp", "otp", "password-new"] and codes() == before, "%s, codes %d -> %d" % (forms, len(before), len(codes())))
    next_window()
    hops, end = sign_in(Browser(), None, [], chain(type_password(new_password, who), type_code(totp(key))))
    check("then the new password signs in with the code of before", end["end"] == "signed-in", repr(end.get("text", end["end"])))


def confirm_address():
    """An invited person who registered with a password confirms the address as the console asks for it
    (kc_action=VERIFY_EMAIL), with the mail's link opened in the same browser and in another one."""
    def send_mail(page, state):
        f = next((f for f in page.forms if "cancel-aia" in f["buttons"]), None)
        if not f or state.get("sent"):
            return None
        state["sent"] = True
        return "POST", f["action"], f["inputs"]

    def proceed(page, state):  # the page another browser gets first
        href = next((l["href"] for l in page.links if "action-token" in l.get("href", "")), None)
        if not href or state.get("proceeded"):
            return None
        state["proceeded"] = True
        return "GET", href, None

    action = {"kc_action": "VERIFY_EMAIL"}
    for name, same in (("vera", True), ("viktor", False)):
        who, browser = "%s@%s" % (name, MAIL), Browser()
        ADMIN_API.make_user(who, False)
        api("POST", "/organizations/%s/member" % S["org"], owner_token(), {"email": who, "role": "MEMBER"})
        accept = "/organization-invites/accept/" + invite_token(S["org"], who)
        token = sign_in(browser, None, [], type_password(PASSWORD, who))[1]["access_token"]
        api_user(token)
        next_second(token)  # of two tokens of one second the API believes the one that does not vouch for the address
        refused, offered = api("POST", accept, token)[0], api("GET", "/account/details", token)[1].get("canConfirmEmail")
        check("%s: an unproven address is refused, and the API offers the confirmation mail" % name,
              refused == 403 and offered is True, "accept %s, canConfirmEmail %s" % (refused, offered))

        old, (verifier, challenge) = set(glob.glob(DIR + "/mail/*.eml")), pkce()
        follow(browser, authorize_url("proxcloud-ui", CALLBACK, challenge, None, action), [], send_mail, verifier=verifier)
        eventually(lambda: set(glob.glob(DIR + "/mail/*.eml")) - old, 30)
        mails = [mailparser.message_from_bytes(open(f, "rb").read(), policy=mailparser.policy.default)
                 for f in set(glob.glob(DIR + "/mail/*.eml")) - old]
        urls = [w for m in mails for w in m.get_body(("plain",)).get_content().split() if "/login-actions/action-token" in w]
        if not check("%s: Keycloak sends one confirmation mail to the address" % name,
                     [m["To"] for m in mails] == [who] and len(urls) == 1, repr([(m["To"], m["Subject"]) for m in mails])):
            continue
        hops, end = follow(browser if same else Browser(), urls[0], [], proceed, verifier=verifier)
        if not same:  # the person comes back to the first browser and presses the button again
            check("%s: the link opened in another browser proves the address and signs nobody in there" % name,
                  end["end"] == "page" and ADMIN_API.user(who)["emailVerified"], repr(end))
            hops, end = sign_in(browser, None, [], extra=action)
        check("%s: back at the console with a token that says the address is proven" % name,
              end["end"] == "signed-in" and claims_of(end["access_token"]).get("email_verified") is True, repr(end.get("text", end["end"])))
        token = end.get("access_token", token)
        row, details = api_user(token)[1], api("GET", "/account/details", token)[1]
        accepted, answer = api("POST", accept, token)
        check("%s: the invitation is accepted, and the mail is not offered again" % name,
              bool(row.get("emailConfirmedAt")) and "canConfirmEmail" not in details and accepted == 202, "accept %s %s" % (accepted, answer))


def smtp_integration(username="", password=""):
    """The operator's SMTP integration, straight into the database (the password in plain text, which the API takes)."""
    sql("proxcloud", """INSERT INTO "thirdPartyIntegration" (id, doc) VALUES ('drill-smtp', '%s') ON CONFLICT (id) DO UPDATE SET doc = EXCLUDED.doc"""
        % json.dumps({"thirdParty": "SMTP", "config": {"domain": "fake-smtp", "port": 25, "username": username,
                      "fromName": "Drill Cloud", "fromEmail": "no-reply@drill.test"}, "secret": {"password": password}}))
    restart_api()


def realm_mail_rule():
    # As an installation made before v0.17.1 has it, with settings changed by hand that Keycloak resets when a write
    # leaves them out.
    device = {"oauth2DeviceCodeLifespan": 607, "oauth2DevicePollingInterval": 12}
    changed = dict({k: str(v) for k, v in device.items()}, parRequestUriLifespan="99", cibaBackchannelTokenDeliveryMode="ping",
                   cibaExpiresIn="300", cibaInterval="9")
    ADMIN_API.call("PUT", "", dict(device, resetPasswordAllowed=True, attributes=dict(ADMIN_API.call("GET", "")["attributes"], **changed)))

    def others():
        return {k: v for k, v in ADMIN_API.call("GET", "").items() if k not in ("smtpServer", "resetPasswordAllowed")}

    def check_others(when):
        now = others()
        check("%s changes no other setting of the realm" % when, now == by_hand,
              repr({k: (by_hand.get(k), now.get(k)) for k in by_hand.keys() | now.keys() if by_hand.get(k) != now.get(k)}))

    by_hand = others()
    check("the settings changed by hand are in the realm", changed.items() <= by_hand["attributes"].items(), repr(by_hand["attributes"]))
    restart_api()
    off = eventually(lambda: realm_mail() == ({}, False))
    check("without a mail server the sign-in page does not offer Forgot password?", off and forgot_link()[1] is None, repr(realm_mail()))
    check_others("turning the link off")

    who = "maya@" + MAIL
    ADMIN_API.make_user(who, True)
    smtp_integration()
    on = eventually(lambda: realm_mail()[1])
    link = forgot_link()[1]
    if not check("the SMTP integration reaches the customer realm and the sign-in page offers Forgot password?",
                 on and link is not None, repr(realm_mail())):
        return
    check_others("writing the mail server")
    browser, url = ask_reset(who)
    new_password = secrets.token_urlsafe(18)
    follow(browser, url, [], choose_password(new_password))
    hops, end = sign_in(Browser(), None, [], type_password(new_password, who))
    check("the link of the mail sets a new password that signs in", end["end"] == "signed-in", repr(end.get("text", end["end"])))

    reset_with_otp()
    confirm_address()

    ADMIN_API.call("PUT", "", {"resetCredentialsFlow": "reset credentials"})  # as before v0.17.1: the job below sets it
    smtp_integration("relay", "drill-mail-secret")
    wrote = eventually(lambda: realm_mail()[0].get("password") == "drill-mail-secret")
    before = realm_mail()
    compose("run", "--rm", "-e", "IMPORT_CACHE_ENABLED=false", "keycloak-config")
    check("a password set in the integration reaches the realm, and the realm job run again keeps the mail server",
          wrote and realm_mail() == before and before[1], "%s -> %s" % (sorted(before[0]), sorted(realm_mail()[0])))
    flow = ADMIN_API.call("GET", "")["resetCredentialsFlow"]
    check("the realm job puts an older realm on the reset flow that asks for the one-time code", flow == "proxcloud reset password", flow)
    logs = subprocess.run(COMPOSE + ["logs", "api", "keycloak"], capture_output=True, text=True).stdout
    trail = sql("proxcloud", """SELECT string_agg(doc::text, ' ') FROM "auditEvent" WHERE doc->>'action' = 'sso.realm_mail_updated'""")
    check("the password is in no log and no audit event", "fake-smtp" in trail and "drill-mail-secret" not in logs + trail, trail[:300])

    ADMIN_API.call("PUT", "", {"smtpServer": {"host": "by-hand.drill.test", "from": "it@drill.test"}})
    restart_api()
    time.sleep(5)
    check("a mail server set in Keycloak by hand stays", realm_mail()[0].get("host") == "by-hand.drill.test", repr(realm_mail()))
    # The command of the self-hosting guide (sso.md).
    kcadm = "/opt/keycloak/bin/kcadm.sh"
    compose("exec", "-T", "-e", "KC_CLI_PASSWORD", "keycloak", kcadm, "config", "credentials", "--config", "/tmp/kcadm.config",
            "--server", "http://localhost:8080", "--realm", "master", "--user", "admin")
    compose("exec", "-T", "keycloak", kcadm, "update", "realms/clients", "--config", "/tmp/kcadm.config", "-s", "smtpServer={}")
    restart_api()
    check("removed there, the portal's comes back", eventually(lambda: realm_mail()[0].get("host") == "fake-smtp"), repr(sorted(realm_mail()[0].items())))

    sql("proxcloud", """DELETE FROM "thirdPartyIntegration" WHERE id = 'drill-smtp'""")
    restart_api()
    check("the integration removed takes the mail server and the link away", eventually(lambda: realm_mail() == ({}, False)), repr(realm_mail()))


# ---------------------------------------------------------------- races
def to_callback(browser, hint, identity):
    """A sign-in up to the provider's answer: the URL of Keycloak's broker endpoint with the code, not yet opened."""
    verifier, challenge = pkce()
    hops, end = follow(browser, authorize_url("proxcloud-ui", CALLBACK, challenge, hint), [])
    query = {k: v[0] for k, v in urllib.parse.parse_qs(urllib.parse.urlsplit(end["url"]).query).items()}
    status, location, _ = browser.fetch("POST", end["url"].split("?")[0], dict(query, claims=json.dumps(identity)))
    return location, verifier


def race(legs):
    """Open the broker endpoints of the legs [(browser, callback, verifier)] at the same instant and follow each to its
    end. Returns the ends and whether the legs ran at the same time."""
    barrier, ends, spans = threading.Barrier(len(legs)), [None] * len(legs), [None] * len(legs)

    def run(i, browser, callback, verifier):
        barrier.wait()
        start = time.monotonic()
        try:
            ends[i] = follow(browser, callback, [], None, "proxcloud-ui", CALLBACK, verifier)[1]
        except Exception as error:  # a leg that dies is an end too; the outcome check judges the accounts
            ends[i] = {"end": "error", "error": str(error)}
        spans[i] = (start, time.monotonic())

    threads = [threading.Thread(target=run, args=(i,) + leg) for i, leg in enumerate(legs)]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    together = all(a[0] < b[1] and b[0] < a[1] for a in spans for b in spans)
    return ends, together


def one_identity_defects(email, alias, sub):
    """What is wrong after two tabs signed one new identity in: anything but one account holding exactly that link."""
    users = ADMIN_API.users(email)
    defects = [] if len(users) == 1 else ["%d accounts" % len(users)]
    if len(users) == 1 and ADMIN_API.links(users[0]["id"]) != [(alias, sub)]:
        defects.append("links %s" % ADMIN_API.links(users[0]["id"]))
    if len(ADMIN_API.linked(alias, sub)) != 1:
        defects.append("%d accounts hold the link" % len(ADMIN_API.linked(alias, sub)))
    return defects


def one_address_defects(email, identities):
    """What is wrong after two providers brought one new address: anything but one account holding one of the links."""
    users = ADMIN_API.users(email)
    if len(users) != 1:
        return ["%d accounts" % len(users)]
    links = ADMIN_API.links(users[0]["id"])
    held = sum(len(ADMIN_API.linked(alias, sub)) for alias, sub in identities)
    return [] if len(links) == 1 and links[0] in identities and held == 1 else ["links %s, %d links in all" % (links, held)]


def races():
    # The control: each check sees the broken outcome it is there to catch, built by hand.
    orphan = ADMIN_API.make_user("race-control-1@" + MAIL, True, None)
    double = ADMIN_API.make_user("race-control-2@" + MAIL, True, None)
    for alias, sub in (("google", "rc-a"), ("google2", "rc-b")):
        ADMIN_API.call("POST", "/users/%s/federated-identity/%s" % (double, alias),
                       {"identityProvider": alias, "userId": sub, "userName": sub})
    check("control: the outcome checks catch an account left without its link and an account with two links",
          one_identity_defects("race-control-1@" + MAIL, "google", "rc-orphan") != []
          and one_address_defects("race-control-2@" + MAIL, [("google", "rc-a"), ("google2", "rc-b")]) != [], "")
    for name, make in (
            ("two tabs, one new identity", lambda i: [("google", "r1-%d" % i)] * 2),
            ("two providers, one new address", lambda i: [("google", "r2a-%d" % i), ("google2", "r2b-%d" % i)])):
        bad, together, collided = [], 0, 0
        for i in range(LOOPS):
            email = "%s-%d@%s" % (name.split(",")[0].replace(" ", "-"), i, MAIL)
            identities = make(i)
            shared = Browser()  # two tabs share one browser; two providers are two people
            legs = []
            for alias, sub in identities:
                browser = shared if identities[0] == identities[1] else Browser()
                legs.append((browser,) + to_callback(browser, alias, google(sub, email)))
            ends, same_time = race(legs)
            together += same_time
            # Both legs reached the account's creation at once: one of them ends on Keycloak's error, not on the
            # re-authentication page a later leg gets.
            collided += any(e["end"] != "signed-in" and "link your account" not in e.get("text", "") for e in ends)
            defects = one_identity_defects(email, *identities[0]) if identities[0] == identities[1] else \
                one_address_defects(email, identities)
            if defects:
                bad.append("loop %d: %s (%s)" % (i, defects, [e["end"] for e in ends]))
        check("%s, %d times at the same instant: one account, one link each time" % (name, LOOPS),
              not bad and together == LOOPS and collided > 0,
              "legs ran together %d/%d, both reached the account's creation at once %d/%d; %s" % (
                  together, LOOPS, collided, LOOPS, bad[:3]))


# ---------------------------------------------------------------- the realm job
def flow_pointers():
    return {a: (ADMIN_API.idp(a).get("firstBrokerLoginFlowAlias"), ADMIN_API.idp(a).get("postBrokerLoginFlowAlias"))
            for a in ("google", "google2")}


def realm_job_again():
    ADMIN_API.call("POST", "/authentication/flows/browser/copy", {"newName": "drill hand-made"})
    ADMIN_API.call("POST", "/identity-provider/instances", {
        "alias": "hand-oidc", "providerId": "oidc", "enabled": False, "config": {
            "clientId": "drill-hand", "clientSecret": "x", "authorizationUrl": ORG_ISS + "/o/oauth2/v2/auth",
            "tokenUrl": ORG_ISS + "/token"}})
    before = (ADMIN_API.flows(), {a: ADMIN_API.idp(a)["internalId"] for a in ("google", "google2", "hand-oidc")}, flow_pointers())
    compose("run", "--rm", "keycloak-config")
    after = (ADMIN_API.flows(), {a: ADMIN_API.idp(a)["internalId"] for a in ("google", "google2", "hand-oidc")}, flow_pointers())
    check("the realm job run again keeps the hand-made flow, the hand-added providers and the flows they point at",
          after == before and "drill hand-made" in after[0], "flows %d -> %d, providers %s" % (len(before[0]), len(after[0]), after[1:]))


def killed_realm_job():
    """keycloak-config-cli changes a flow in use by pointing its providers at Keycloak's stock flow for a moment. A job
    killed then leaves them there; the API's reconcile puts the product's flow back."""
    clients = json.load(open(os.path.join(os.environ["DRILL_SRC"], "..", "..", "deploy", "compose", "keycloak-config", "clients.json")))
    mid = None
    for attempt in range(6):
        changed = os.path.join(DIR, "changed")
        os.makedirs(changed, exist_ok=True)
        for f in clients["authenticationFlows"]:
            if f["alias"] == FIRST:
                f["description"] = "drill change %d" % attempt  # a changed flow each time: the job makes it again
        with open(os.path.join(changed, "clients.json"), "w") as out:
            json.dump(clients, out)
        os.chmod(changed, 0o755)
        os.chmod(os.path.join(changed, "clients.json"), 0o644)
        name = "proxcloud-sso-drill-killed-job"
        job = subprocess.Popen(COMPOSE + ["run", "--rm", "--name", name, "-v", changed + ":/config:ro", "keycloak-config"],
                               stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        while job.poll() is None:
            if ADMIN_API.idp("google").get("firstBrokerLoginFlowAlias") != FIRST:
                subprocess.run(["docker", "kill", name], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
                break
        job.wait()
        subprocess.run(["docker", "rm", "-f", name], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        mid = flow_pointers()
        if any(first != FIRST for first, post in mid.values()):
            break
    if not check("the realm job killed while it changes a flow leaves the providers off the product's flow",
                 any(first != FIRST for first, post in mid.values()), "%s after %d attempts" % (mid, attempt + 1)):
        return
    # The next run of the job makes the flow again if the kill left it half made. Without the import cache: the killed
    # run never stored its checksum (the last step of an import), so the realm still holds the checksum of the files
    # the job runs with now and a cached run would skip the realm.
    rerun = subprocess.run(COMPOSE + ["run", "--rm", "-e", "IMPORT_CACHE_ENABLED=false", "keycloak-config"],
                           stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
    print(rerun.stdout, end="", flush=True)
    if not check("the realm job run again after the kill makes the product's flow", rerun.returncode == 0
                 and FIRST in ADMIN_API.flows(), "exit %d" % rerun.returncode):
        return
    restart_api()
    restored = eventually(lambda: all(first == FIRST for first, post in flow_pointers().values()))
    check("the API's reconcile puts the product's flow back on every provider", restored, "%s -> %s" % (mid, flow_pointers()))


SCENARIOS = (pins, new_person, mcp_audience, invited_person, second_provider, other_external_id, no_address, unverified_google,
             password_account, address_is_fixed, console_link, otp_after_social, another_user_in_the_session, org_rules,
             org_source_is_fixed, saml_signatures, guests, verify_email_rule, realm_mail_rule, races, realm_job_again, killed_realm_job)

if __name__ == "__main__":
    only = os.environ.get("DRILL_ONLY", "").split()
    if set(only) - {s.__name__ for s in SCENARIOS}:
        sys.exit("DRILL_ONLY names no scenario of this drill: " + " ".join(only))
    setup()
    for scenario in [s for s in SCENARIOS if not only or s.__name__ in only]:
        print("== " + scenario.__name__, flush=True)
        try:
            scenario()
        except Exception as error:  # the next scenario still runs; this one counts as failed
            check(scenario.__name__ + " stopped", False, "%s: %s" % (type(error).__name__, error))
    print("\n%d check(s) failed: %s" % (len(FAILED), FAILED) if FAILED else "\nevery check passed")
    sys.exit(1 if FAILED else 0)
