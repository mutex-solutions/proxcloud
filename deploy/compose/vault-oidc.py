#!/usr/bin/env python3
"""Render the opt-in Vault client or compare an external realm's sign-in results offline."""
import argparse
import json
from pathlib import Path
import re
import sys


config = Path(__file__).resolve().parent / "keycloak-config"
parser = argparse.ArgumentParser(description=__doc__)
mode = parser.add_mutually_exclusive_group()
mode.add_argument("--client", action="store_true", help="external realm: output only the client, without a secret")
mode.add_argument("--check", nargs=2, metavar=("ISSUER", "BROKER"), help="compare client, verified claims and granted scope on stdin")
parser.add_argument("hosts", nargs="+", help="exact public Vault DNS names")
args = parser.parse_args()
client = json.loads((config / "vault-client.json.tmpl").read_text())
cli, browser = client["redirectUris"]
client["redirectUris"] = [cli]
for host in dict.fromkeys(args.hosts):
    if len(host) > 253 or not re.fullmatch(r"([a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?\.)+[a-z]([-a-z0-9]{0,61}[a-z0-9])?", host):
        parser.error("expected an exact lower-case Vault DNS name")
    client["redirectUris"].append(browser.replace("vault.example.org", host))

if args.check:
    issuer, broker = args.check
    try:
        result = json.load(sys.stdin)
        actual, claims = result["client"], result["claims"]
        audience = claims["aud"]
        if isinstance(audience, str):
            audience = [audience]
        [required] = client["protocolMappers"]
        ok = (issuer.startswith("https://") and issuer.rstrip("/").split("/")[-1] != "master"
              and claims["iss"] == issuer and broker and claims["idp"] == broker and claims["email_verified"] is True
              and isinstance(claims["sub"], str) and claims["sub"].strip()
              and re.fullmatch(r"[^@\s]+@[^@\s]+", claims["email"])
              and isinstance(claims["scope"], str) and "proxcloud-sso" in claims["scope"].split()
              and isinstance(audience, list) and client["clientId"] in audience and claims["azp"] == client["clientId"]
              and sorted(actual["redirectUris"]) == sorted(client["redirectUris"])
              and set(client["defaultClientScopes"]) <= set(actual["defaultClientScopes"])
              and any(m["protocol"] == required["protocol"] and m["protocolMapper"] == required["protocolMapper"]
                      and required["config"].items() <= m["config"].items() for m in actual["protocolMappers"])
              and all(actual[key] == val for key, val in client.items()
                      if key not in {"secret", "redirectUris", "defaultClientScopes", "protocolMappers"}))
    except (ValueError, TypeError, KeyError, AttributeError):
        ok = False
    if not ok:
        sys.exit("vault-oidc: check the customer issuer, confidential client, redirects, scopes and brokered claims")
    print("vault-oidc: matched")
elif args.client:
    del client["secret"]
    print(json.dumps(client, indent=2))
else:
    realm = json.loads((config / "clients.json").read_text())
    realm["clients"].append(client)
    print(json.dumps(realm, indent=2))
