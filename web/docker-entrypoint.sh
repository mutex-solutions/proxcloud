#!/bin/sh
# Generates what depends on the deployment, then serves the static bundle:
#   /usr/share/nginx/html/config.js             the runtime config the SPA reads (window.__PROXCLOUD__)
#   /etc/nginx/proxcloud/security-headers.conf  the response headers nginx.conf includes in every location
# Both come from the chart-injected env. PROXCLOUD_APP (client|admin) is set by the image build.
set -e

if [ -n "${PROXCLOUD_API_HOST:-}" ]; then
  API_URL="${PROXCLOUD_API_HOST}${PROXCLOUD_API_PREFIX:-/api-v1}"
else
  API_URL="${PROXCLOUD_API_URL:-}"
fi
ISSUER="${PROXCLOUD_OAUTH2_ISSUER:-}"

# Plain HTTP on a non-localhost origin is not a secure context, so the browser has no WebCrypto and
# the console cannot do PKCE. It refuses to sign in there unless this says the site is served that
# way on purpose (docs/configuration.md).
case "${PROXCLOUD_ALLOW_INSECURE_AUTH:-}" in
  true|TRUE|True|1|yes) ALLOW_INSECURE_AUTH=true ;;
  *) ALLOW_INSECURE_AUTH=false ;;
esac

# The inside of a JavaScript string literal: control characters dropped, backslash and double quote
# escaped, and "<" written as an escape so no value can ever close a script element.
js_string() {
  printf '%s' "$1" | tr -d '\000-\037' | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g' -e 's/</\\u003c/g'
}

cat > /usr/share/nginx/html/config.js <<CFG
window.__PROXCLOUD__ = {
  apiUrl: "$(js_string "$API_URL")",
  authIssuer: "$(js_string "$ISSUER")",
  authClientId: "$(js_string "${PROXCLOUD_OAUTH2_CLIENT_ID:-}")",
  authScope: "$(js_string "${PROXCLOUD_OAUTH2_SCOPE:-openid profile email}")",
  allowInsecureAuth: ${ALLOW_INSECURE_AUTH}
};
CFG
# Redirection keeps an existing mode or inherits umask; nginx workers must read it.
chmod 0644 /usr/share/nginx/html/config.js

# scheme://host[:port] of an absolute http(s) URL. Prints nothing for a relative URL (the console's
# own origin, which 'self' covers) and for a host with any character outside [A-Za-z0-9.:-] and
# brackets: the result is written into an nginx string and sent as an HTTP header.
origin() {
  printf '%s' "$1" | tr -d '\000-\037' | sed -n -E 's#^(https?://[][A-Za-z0-9.:-]+)(/.*)?$#\1#p'
}

API_ORIGIN="$(origin "$API_URL")"
ISSUER_ORIGIN="$(origin "$ISSUER")"
# The server console is a WebSocket on the API's host (ws for http, wss for https).
API_WS_ORIGIN="$(printf '%s' "$API_ORIGIN" | sed 's/^http/ws/')"

# More origins the console may call, space separated: an identity provider whose token or userinfo
# endpoint is on another host than its issuer, or an API whose public URL differs from the one above.
EXTRA_CONNECT=""
set -f
for src in ${PROXCLOUD_CSP_CONNECT_SRC:-}; do
  case "$src" in
    *[!A-Za-z0-9.:/*_-]*) echo "docker-entrypoint: PROXCLOUD_CSP_CONNECT_SRC: ignored a source with a character a CSP source cannot hold" >&2 ;;
    https://*|http://*|wss://*|ws://*) EXTRA_CONNECT="$EXTRA_CONNECT $src" ;;
    *) echo "docker-entrypoint: PROXCLOUD_CSP_CONNECT_SRC: ignored '$src' (want http(s):// or ws(s)://)" >&2 ;;
  esac
done
set +f

# Images and embedded pages come from sites an operator names (a logo URL, a custom menu page,
# an avatar): any https site, and any http site too on an installation that runs on plain HTTP.
if [ "$ALLOW_INSECURE_AUTH" = true ]; then ANY_SITE="https: http:"; else ANY_SITE="https:"; fi

FORM_ACTION="'self'"
if [ "${PROXCLOUD_APP:-client}" = admin ]; then
  # The manifest is posted directly to GitHub, without loading a third-party script.
  FORM_ACTION="$FORM_ACTION https://github.com"
  # The operator console takes no payments.
  SCRIPT_SRC="'self'"
  CONNECT_SRC="'self' $API_ORIGIN $ISSUER_ORIGIN$EXTRA_CONNECT"
  # The template preview is a srcdoc frame; nothing else is embedded.
  FRAME_SRC="'self'"
  PERMISSIONS="camera=(), microphone=(), geolocation=(), payment=()"
else
  # Card payments: Stripe.js and the Airwallex components SDK are loaded from their own hosts and
  # draw the card fields in frames of theirs (web/client/src/pages/billing, src/lib/airwallex.ts).
  SCRIPT_SRC="'self' https://js.stripe.com https://*.js.stripe.com https://*.airwallex.com"
  CONNECT_SRC="'self' $API_ORIGIN $API_WS_ORIGIN $ISSUER_ORIGIN$EXTRA_CONNECT https://api.stripe.com https://*.airwallex.com"
  # Custom menu items (More) embed a page an operator configured, on any site: the scheme is all
  # that can be named here. The frame itself is sandboxed (src/pages/MorePage.tsx).
  FRAME_SRC="'self' $ANY_SITE"
  PERMISSIONS="camera=(), microphone=(), geolocation=(), payment=(self)"
fi

# style-src 'unsafe-inline': the charts and the UI primitives set style attributes. Scripts get no
# such exception: every script is a file of this image or of a payment provider named above.
CSP="default-src 'self'; script-src $SCRIPT_SRC; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob: $ANY_SITE; font-src 'self' data:; connect-src $CONNECT_SRC; frame-src $FRAME_SRC; worker-src 'self' blob:; object-src 'none'; base-uri 'self'; form-action $FORM_ACTION; frame-ancestors 'none'"
CSP="$(printf '%s' "$CSP" | tr -s ' ')"

mkdir -p /etc/nginx/proxcloud
# No Strict-Transport-Security here: this nginx speaks plain HTTP behind the ingress or proxy that
# terminates TLS, and that is where HSTS belongs (docs/configuration.md).
cat > /etc/nginx/proxcloud/security-headers.conf <<CONF
# Generated by /docker-entrypoint-proxcloud.sh at container start. Do not edit.
add_header X-Content-Type-Options "nosniff" always;
add_header Referrer-Policy "strict-origin-when-cross-origin" always;
add_header X-Frame-Options "DENY" always;
add_header Permissions-Policy "$PERMISSIONS" always;
add_header Content-Security-Policy "$CSP" always;
CONF
chmod 0644 /etc/nginx/proxcloud/security-headers.conf

exec nginx -g 'daemon off;'
