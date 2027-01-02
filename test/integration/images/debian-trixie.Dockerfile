# The guests of the real-guest load balancer tests on Debian 13 (test/integration/lb_guest_test.go): two targets of one
# base, the distribution's own image. The packages are the distribution's, at the versions its mirror serves on the day
# of the build: nothing is pinned or held, and recommended packages come along as on an appliance (ipvsadm with
# keepalived). No service is started here; a test removes policy-rc.d and runs systemd as PID 1, in privileged mode.
#
# The base is pinned by digest (Dependabot moves it, .github/dependabot.yml). REFRESH is part of the cache key of each
# package layer: CI passes the ISO week (test.yml), so the first run of a week installs from the mirror again and a
# later run takes the layer from the cache, for as long as the cache keeps it.
FROM debian:trixie@sha256:db311a288aef4e4e0a3c2c1de9a948150774c7a16ac449fc117c899faff8902c AS distro

# Target "install": the guest of the two tests of the product's own install lines, TestLBApplianceServesWhatIsRecorded
# and TestLBSingleApplianceInstalls. What those tests need of their own is installed, as a cloud image has it: systemd,
# procps and sshd (which the product's install masks). What the install lines install (haproxy, socat, keepalived,
# iproute2, nftables) is downloaded and not installed: while a test runs, the product's apt-get installs it from the
# mirror's current lists when the mirror answers, and from these files and the lists kept here when it does not
# (apt-get update fails then and leaves the lists as they are). docker-clean goes: it deletes the files at every
# apt-get update. So no test installs anything itself, and an outage of the mirror fails no test.
# TestLBApplianceOfAPreparedImage runs on this target too: there the script of the product's own images
# (images/packer/scripts/lb-packages.sh) installs the same files, with ipvsadm, which keepalived recommends.
FROM distro AS install
ARG REFRESH=local
RUN set -eu; export DEBIAN_FRONTEND=noninteractive; \
    rm -f /etc/apt/apt.conf.d/docker-clean; \
    pkgs="systemd-sysv procps openssh-server"; product="haproxy socat keepalived iproute2 nftables"; \
    n=1; until apt-get update -qq && apt-get install -y -qq $pkgs >/dev/null && apt-get clean && apt-get install -y -qq --download-only $product >/dev/null; do \
      [ "$n" -lt 3 ] || { echo "mirror: apt-get did not install [$pkgs] or download [$product] in 3 tries (refresh $REFRESH): if the lines above are fetch errors, the distribution's package mirror did not answer" >&2; exit 1; }; \
      n=$((n+1)); sleep 10; \
    done; \
    { echo "refresh $REFRESH"; dpkg-query -W -f='${Package} ${Version}\n' $pkgs systemd; echo "downloaded, not installed:"; ls /var/cache/apt/archives | grep '\.deb$'; } | tee /etc/proxcloud-lb-test-image

# Target "apps": leave the app packages uninstalled. The tests exercise the real apt install from the
# signed indexes and archives saved here, with the guest's mirror unavailable. The key of Tailscale's
# repository is fetched only to save its signed index: the test checks that index with the key that the app carries.
FROM distro AS apps
ARG REFRESH=local
STOPSIGNAL SIGRTMIN+3
RUN set -eu; export DEBIAN_FRONTEND=noninteractive; \
    rm -f /etc/apt/apt.conf.d/docker-clean; \
    base="systemd-sysv procps iproute2 ca-certificates"; product="wordpress nginx php php-fpm php-cli mariadb-server curl valkey-server unattended-upgrades nftables jq python3-bcrypt"; \
    n=1; until apt-get update -qq && apt-get install -y -qq $base >/dev/null && apt-get clean \
        && fpm=$(LC_ALL=C apt-cache depends php-fpm | awk '/Depends: php[0-9.]+-fpm$/ { print $2; exit }') \
        && test -n "$fpm" && apt-get install -y -qq --download-only $product "libapache2-mod-${fpm%-fpm}-" >/dev/null; do \
      [ "$n" -lt 3 ] || { echo "mirror: could not prepare app test packages (refresh $REFRESH)" >&2; exit 1; }; \
      n=$((n+1)); sleep 10; \
    done; \
    echo 'deb [signed-by=/usr/share/keyrings/tailscale.gpg] https://pkgs.tailscale.com/stable/debian trixie main' > /etc/apt/sources.list.d/tailscale.list; \
    n=1; until /usr/lib/apt/apt-helper download-file https://pkgs.tailscale.com/stable/debian/trixie.gpg /usr/share/keyrings/tailscale.gpg >/dev/null \
        && apt-get update -qq && apt-get install -y -qq --download-only tailscale >/dev/null; do \
      [ "$n" -lt 3 ] || { echo "mirror: could not download tailscale (refresh $REFRESH)" >&2; exit 1; }; \
      n=$((n+1)); sleep 10; \
    done; \
    rm /etc/apt/sources.list.d/tailscale.list /usr/share/keyrings/tailscale.gpg; \
    printf '%s\n' 'Acquire::http::Proxy "http://127.0.0.1:9";' 'Acquire::https::Proxy "http://127.0.0.1:9";' 'Acquire::Retries "0";' > /etc/apt/apt.conf.d/99-app-test-offline

# The default target: the guest of the other load balancer tests, with every package those tests would install from the
# mirror while they run. openssh-server is left out on purpose: baked in here, sshd would run in every other guest.
FROM distro
ARG REFRESH=local
RUN set -eu; export DEBIAN_FRONTEND=noninteractive; \
    pkgs="systemd-sysv procps iproute2 socat openssl tcpdump nftables keepalived haproxy needrestart"; \
    n=1; until apt-get update -qq && apt-get install -y -qq $pkgs >/dev/null; do \
      [ "$n" -lt 3 ] || { echo "mirror: apt-get did not install [$pkgs] in 3 tries (refresh $REFRESH): if the lines above are fetch errors, the distribution's mirror did not answer" >&2; exit 1; }; \
      n=$((n+1)); sleep 10; \
    done; \
    rm -rf /var/lib/apt/lists/*; \
    { echo "refresh $REFRESH"; dpkg-query -W -f='${Package} ${Version}\n' $pkgs systemd ipvsadm 2>&1 || true; } | tee /etc/proxcloud-lb-test-image
