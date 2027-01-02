# Load balancers

A load balancer gives your servers one public address and spreads traffic across them. Servers that stop answering are left out until they answer again.

If your operator offers it, you can set a [reverse name](/docs/guides/servers#reverse-name) for its public address.

## What you pay for

A load balancer runs on its own small VMs in your project: two with high availability (the default), one without. Each costs what a server of that size costs, plus its disk, and the load balancer adds its public address and the traffic on that address. It counts in your quota the same way: two servers and one public address with high availability. The VMs do not appear under **Servers**; the load balancer's page lists them. You will see them, their disks and the address on your bill.

## Create one

Under **Network → Load balancers**, press **Create load balancer** and pick a name, the network your servers are on, a public network and a size. Where your operator limits the network speed, it stands behind the size and is the most that each network card of the load balancer carries in each direction. The network must be one whose addresses the platform assigns, which is the usual kind. **High availability** is on unless you turn it off.

A load balancer needs three things from the site that only your operator can provide: a public network allowed for your project, a free public address in your quota, and the image the load balancer runs on. The dashboard's **Quota & usage** card shows how many public addresses are in use and lists them with what holds each one (a server, a load balancer, a Service of a Kubernetes cluster). When one is missing, the page says which and **Create load balancer** is disabled, so you do not find out by a failed create. File shares have a similar notice when your project's networks cannot reach the file server.

The status reads `build` for a few minutes while the VMs boot and install what they need, then `active`.

## High availability

With high availability the load balancer runs on two VMs, called appliances. One holds the public address and carries the traffic; the other waits. When the active one fails, stops, or its HAProxy stops, the other takes the address over within a few seconds (about 4 seconds when a VM dies, under a second when one is stopped on purpose). Connections open at that moment are cut, and clients connect again.

The page lists both appliances, the node each runs on, and which one holds the address. The status reads:

- `active`: both answer and one holds the address.
- `degraded`: only one answers, or both hold the address because they cannot hear each other. The page says which. The load balancer keeps serving. A VM that was stopped is started again at the platform's next check, every 15 minutes where the site runs it, and the status usually goes back to `active` a minute or two after that.
- `down`: neither answers.

Where both appliances run on the same node, which happens on a site with one node and on some networks, the page says so: the load balancer then survives the failure of an appliance, not the loss of the node.

A load balancer made before high availability existed, or with it turned off, runs on one VM. It cannot be changed into a pair: create a new load balancer (it gets a new address) and delete the old one.

### Replace appliances

**Replace appliances** builds both VMs again from the current image, one at a time, so the address keeps answering: an appliance that is not in order goes first, and the one that carries the traffic goes last, once the other one is ready. Traffic switches once, in about a second. Use it to get updated software, or to rebuild an appliance that is gone. It takes a few minutes per appliance, and the load balancer cannot be deleted while it runs.

If a new appliance cannot be built, for example because your operator turned the load balancer's flavor off, the page says why and nothing is changed. The same happens while the platform cannot see one of the load balancer's VMs: ask your operator to check it. An appliance whose host is down is not replaced either, because it may still run there: the other one keeps serving, and the first is the standby again when its host is back. Until then the load balancer cannot be deleted. If the host stays down, ask your operator. If a replace stops halfway, the reason stays under **Appliances** until you press **Replace appliances** again.

## A Kubernetes cluster's load balancer

A load balancer named `k8s-…` whose row names a Kubernetes cluster belongs to that cluster: its Services of type `LoadBalancer` make it ([Kubernetes clusters](/docs/guides/kubernetes)). Its page lists those Services with their addresses, each port with its protocol (TCP, UDP, or TLS and HTTPS for a port that ends TLS) and how many workers answer, and links to the cluster. It has no listeners, pools or **Delete** for you to change: change the cluster's Services instead, and it is deleted with the cluster. **Replace appliances** works as on any load balancer.

What this page says about UDP, TLS and health checks holds for a cluster's Services too, with three differences. The options are set on the Service, with annotations ([Options](/docs/guides/kubernetes#options)). A certificate comes from a Secret of the cluster, not from the **Certificates** page, and is renewed by changing the Secret ([TLS from a Secret](/docs/guides/kubernetes#tls-from-a-secret)). And a UDP port of a Service has no payload and no required reply: its check is the datagram of random bytes with a ping, or the Service's health port with `externalTrafficPolicy: Local`.

## Add listeners, pools and servers

- A **pool** is a set of your servers. Choose how to spread traffic: round robin, least connections, or by source address.
- Each server in a pool has a **port** and a **weight**. A server with twice the weight gets twice the traffic.
- A **listener** opens a port on the public address and forwards it to a pool. Its **protocol** is TCP, TLS, HTTP, HTTPS or, on a load balancer with high availability, UDP. The pool speaks TCP behind a TCP or TLS listener, HTTP behind an HTTP or HTTPS listener and UDP behind a UDP listener: a pool serves listeners of one kind, so changing a listener's protocol can change its pool and the pool's other listeners with it. Under **Allowed sources** you can list the networks that may connect, such as `203.0.113.0/24`; empty means any address. Other clients are dropped before they reach the load balancer.
- A listener's **connection limit** is the most connections it holds open at a time; further clients wait until one closes. Empty means no limit of its own. The load balancer as a whole holds 20000. Its **idle timeout** closes a client's connection after that many seconds without data (60 when empty).
- **Session persistence** by source address keeps each client address on the server it first reached, until that address has made no new connection for the time you set (three hours when empty). The load balancer forgets these choices when you save a change and when the other appliance takes over, and clients are then spread afresh. Where HTTP routing is offered, an HTTP pool can use a cookie instead ([Route HTTP requests](#route-http-requests)).
- **PROXY protocol** on a pool passes the client's address to your servers in a PROXY header, version 1 (a text line) or 2 (binary). Turn it on only when your servers expect that header, in that version. **Health checks carry the header too** when they go to the port that takes the traffic, so a server that accepts connections only with the header is checked correctly. A health check with a **port** of its own carries no header, also when that port is the same number: whatever answers there must take a plain connection. So leave the check's port empty for a server that expects the header on every connection, and give the check its own port only for a health endpoint that speaks without it.
- A pool's **connect timeout** is how long a server may take to accept a connection before the next server is tried (2 seconds when empty), and its **server idle timeout** closes a connection after that many seconds without data from the server (60 when empty). For long-lived connections such as a database or a websocket, raise both idle timeouts. The load balancer checks a TCP connection that is silent for a minute and closes it about 30 seconds later when the other end is gone; turn on TCP keepalive in your clients too, because nobody can tell a client whose load balancer failed.

HTTP routing, TLS and UDP have sections of their own below.

Press **Save configuration**. If the listeners or pools changed while you were editing, the console keeps your draft and refuses to overwrite the newer configuration. Note your edits, select **Reload and discard draft** and review the changes before saving again.

A saved change reaches the load balancer within seconds. If HAProxy refuses it, the page shows why and the load balancer keeps running the last configuration that worked.

Only servers of this project, on the load balancer's own network and subnet, can be added. HTTP pools add the client's address to the `X-Forwarded-For` header. It is added **after** anything the client sent in that header: the last value is the one the load balancer wrote; earlier values come from the client and prove nothing. Make your servers read the last value only. If you need an address a client cannot forge and cannot rely on that rule in your server, turn on the pool's PROXY protocol: the address then travels outside the request, where a client cannot write. To serve HTTPS, either let the load balancer end TLS ([TLS and HTTPS](#tls-and-https)) or use a TCP listener on port 443 and end TLS on your servers.

## Route HTTP requests

When your operator offers HTTP routing on the load balancer's compute location, open a tenant load balancer under **Network → Load balancers**. Add HTTP pools for your applications, then add an HTTP or HTTPS listener. Under **Routing rules**, add up to 16 rules per listener. A pool can be used only by rules. The listener still needs a **Default pool**, which can be empty if unmatched requests should get a 503.

The load balancer tries rules from top to bottom; the first match wins. Each rule needs a host, a path condition, or both. When given both, both must match. Enter one literal DNS name, without a port, wildcard, IP address or trailing dot. Host matching ignores letter case and the request's port; it uses the HTTP Host, not TLS SNI. Paths are case-sensitive and use the raw path without its query. An exact path matches only itself; the prefix `/api` matches `/api` and `/api/v1`, not `/apix` or `/api%2Fv1`. Paths start with `/`, have at most 200 characters, and take letters, digits and `/ . _ ~ -` only, with no empty interior, `.` or `..` segments. A prefix other than `/` has no trailing slash.

- **Forward to a pool** sends the request to that HTTP pool. If it has no healthy servers, the response is 503, not a retry against a later rule or the default. Health checks still run for pools used only by rules; choose a readiness endpoint that does not require a particular Host header.
- **Redirect to HTTPS** returns 308 to the rule's configured host and preserves the path and query. It needs an HTTP listener, a specified host, and an HTTPS listener on port 443 on the same load balancer. The HTTPS listener needs a currently usable certificate whose SAN covers that host. New or changed rules naming a host on an HTTPS listener also need matching SAN coverage. The first selected certificate is still the fallback for clients without a matching SNI name.
- **Fixed answer** returns a plain-text 200, 403, 404 or 503. Rules route requests; they do not authenticate or authorize clients.

An HTTP listener passes `X-Forwarded-Proto` through unchanged until you add the first rule. It then sets the header to `http` on every forwarded request, even when no rule matches and the request goes to the default pool. If a proxy or CDN ends TLS, connect it to an HTTPS listener so your servers see `https` and do not redirect visitors back to HTTPS repeatedly.

**Tiếng Việt:** Khi chưa có quy tắc, trình lắng nghe HTTP giữ nguyên `X-Forwarded-Proto`. Từ quy tắc đầu tiên, mọi yêu cầu được chuyển tiếp đều có giá trị `http`, kể cả yêu cầu không khớp quy tắc nào và đi đến nhóm máy chủ mặc định. Nếu proxy hoặc CDN kết thúc TLS, hãy cho proxy hoặc CDN kết nối đến trình lắng nghe HTTPS để máy chủ nhận giá trị `https` và tránh vòng lặp chuyển hướng.

For an HTTP pool, choose **Cookie** under **Session persistence** to keep returning clients on the same member while it is available. Count both default and rule forwards: the pool must receive requests through HTTP or through HTTPS, not both. HTTPS cookies use `Secure`. The idle timeout is at most 86400 seconds; 0 or empty means 10800 seconds. The cookie is a routing hint, not identity or shared application state. Rules, cookies, certificates and checks add no separate charge or quota unit.

**Save configuration** saves the listeners and pools together. **Configuration saved — pending on the load balancer** means the desired configuration is stored, not yet applied. Wait for **Configuration applied**, then test your host and path; `ACTIVE` and member health do not prove rollout. **Configuration changed since your save** means that someone else saved another configuration after yours: review what the page shows before you change it again. A pool member marked `gone` keeps the configuration pending: its server was deleted or moved, so remove it and save again. On a pair, a failover during rollout can reach an appliance still serving the prior configuration. If a save fails, the draft stays visible. If the load balancer is busy, try again; if the save was refused because of a draft setting, correct it and save again. If the configuration changed since it was read, keep a note of your changes, select **Reload and discard draft**, and reapply them to the latest configuration. After a lost response, reload and check what was saved before retrying. To undo an applied change while the offer is open, reload, restore the previous settings and save again.

If the operator closes the offer, existing policies keep serving. You can remove any individual rules without reordering survivors, and remove cookie persistence. If you remove a cookie pool's last reference, remove its cookie persistence in the same save or keep a valid reference. Closed locations do not accept new, edited or moved rules, or new or retimed cookies. When policy is read-only, it is shown without controls to change it.

After removing the last rule or cookie, wait for **Configuration applied** even if the load balancer is `ACTIVE`. You can reopen the page to check progress while the offer is closed.

**Tiếng Việt:** Sau khi xóa quy tắc hoặc cookie cuối cùng, hãy chờ **Configuration applied** ngay cả khi bộ cân bằng tải đang ở trạng thái `ACTIVE`. Bạn có thể mở lại trang để kiểm tra tiến độ ngay cả khi nhà cung cấp đã tắt tính năng này.

Cluster-managed load balancers do not use this editor. To route by host or path for managed Kubernetes, use an `HTTPRoute` attached to the cluster's Gateway, not rules on the cluster's load balancer.

## TLS and HTTPS

A **TLS** or **HTTPS** listener ends TLS on the load balancer, with a certificate of your project, and speaks plain to your servers:

- **HTTPS** speaks HTTP to the pool. Your servers read the client's address in the **last** value of `X-Forwarded-For` (the load balancer adds it after anything the client sent in that header, as described above: earlier values prove nothing) and the scheme in `X-Forwarded-Proto: https` (whatever the client sent in that header is replaced). Clients may use HTTP/2 or HTTP/1.1; your servers are spoken to in HTTP/1.1.
- **TLS** passes the bytes on as TCP, for any protocol over TLS. Turn on the pool's PROXY protocol if your servers need the client's address.

The connection from the load balancer to your servers is not encrypted: it stays on your project's network. If it must be encrypted too, use a TCP listener and end TLS on the servers.

Pick one or more certificates on the listener. A client gets the certificate that holds the host name it asks for; the **first** certificate answers every other name, and clients that ask for none. The load balancer accepts TLS 1.2 and 1.3 with modern ciphers only; this is not configurable.

### Certificates

Upload a certificate on the **Certificates** page: a name, the certificate chain as PEM text (your server's certificate first, then each intermediate; this is `fullchain.pem` from most tools) and its private key (RSA of 2048 bits or more, or ECDSA P-256 or P-384, without a passphrase). Every certificate of the chain must be signed with SHA-256 or stronger: one signed with SHA-1 or MD5 is refused, and the answer names it by its place in the chain. A root certificate, which signed itself, is not held to that. The page then shows the names the certificate is valid for, when it expires, its SHA-256 fingerprint and which load balancers use it. An expired certificate is accepted with a warning: clients will refuse it.

A project holds at most 50 certificates. The certificate of each [custom domain of a function](/docs/guides/functions#custom-domains) counts too, although this page does not list it.

The page and each listener warn from 30 days before a certificate expires. Nothing renews an uploaded certificate for you. Where your site also gets certificates by itself (below), the owners of the project get a mail 30, 14, 7 and 1 days before, about one that no listener uses as well: delete what you need no more.

On a listener, **New certificate** opens the same form without leaving the load balancer. The certificate is then on the listener, and **Save configuration** puts it into service.

### A certificate the portal gets and renews

Not every site offers this. Where yours does, the button on the **Certificates** page reads **New certificate**, and the form has a tab **Get certificate**:

1. **Domain names**, one on each line. `*.shop.example.org` does not cover `shop.example.org` itself: add both. When you leave the field, the page says for each domain what is to be done to prove that it is yours, and whether the authority's weekly limit makes it wait. The button orders the certificate only after that. The names become public: every certificate of a public authority is listed in the transparency logs.
2. **What is to be done**, for each domain. You can send the form before it is done, and close the page: the portal looks again by itself.
   - *Nothing to do*, when the domain is one of your [DNS zones](/docs/guides/dns), here or at Cloudflare, or when the portal has saved proof that your DNS token can write to this name. The portal saves only the latest proof for each token and zone. You can still order the certificate without saved proof for this name. The portal tries to write a TXT record for some minutes and takes it out again. The domain has to use the name servers of that zone; while it uses others, the page names the ones to set.
   - *Add one CNAME record, once*, when the DNS of the domain is anywhere else and your provider set this up. Copy **Name**, **Type** and **Target** into the DNS of the domain. The record is for the certificate alone, and your website and mail stay where they are. It covers the domain and the wildcard below it. **Leave it there**: every renewal is proved with it, and you never touch your DNS again. While it is there, whoever may manage resources in your project can get certificates for this domain; delete the record to end that. Many DNS forms add the domain to the name by themselves: there, enter only the part before it, such as `_acme-challenge.shop` for `shop.example.org`. The form looks every ten seconds whether the record is right. A new one can take up to an hour to be seen, because DNS servers remember for a while that a name was not there. There is no need to make it again.
   - *A token*, if your DNS provider is listed. Where a CNAME record works too, the token form is folded below it. Prefer the record, especially if the key reaches more than one domain. If neither is offered for your domain, upload a certificate. To switch from a token to a CNAME, open **Names** of the certificate, or a new form with the name. If the page shows a record below the line about the token, add it. Once the page says the record is right, this name no longer needs the token.
3. **Get certificate**. The row says how far it is and when it renews. When a renewal fails, the certificate in use keeps serving, and the row says why and when the next try comes: after 1, 2, 4, 8 and 16 hours, then once a day. Once you mended the cause, **Renew now** (or **Try again**, for a first certificate) does not wait for that.
4. **Use it**: add it on a TLS or HTTPS listener on the load balancer's own page, or start there with **New certificate**. It can be added behind the certificates a listener has while it is still being issued. A listener that is served without TLS today cannot change to TLS or HTTPS while any certificate you give it is still being issued: change its protocol when they are active.

A certificate is renewed one third of its lifetime before its end, or earlier when the authority asks for it. Every load balancer that uses it gets the new one by itself, and you change no listener.

**Let the portal renew**, beside an uploaded certificate, does the same for one you have: the uploaded one keeps serving until the new one is there, and no listener is edited. If the portal cannot get it, nothing changes. **Replace**, with files of your own, ends it. **Renew now** gets a new certificate with a new key, three times in seven days at most; to look again while it waits for your DNS or a limit does not count. **Names** changes what a certificate is valid for.

**When something is wrong**, the row says it, and the owners of the project get one mail: a renewal has not come through for three days, the certificate ends in 7, 3 or 1 days, or a load balancer has not taken the current one for a day (also an uploaded one, and a load balancer that you stopped yourself). The row also says whether the mail went out; a site without a mail server sends none, so look at the page.

- **Waiting, and a limit is named.** The authority gives only so many certificates in a week for one domain. The page names the day the next try is expected.
- **The DNS provider refused the token.** Replace it, or connect the domain with another one. The portal then goes on by itself. If the page shows a CNAME record as well, that one does it without a token.
- **Add one CNAME record, for a certificate that was renewed before.** The record is gone, or it leads somewhere else, or the DNS zone was deleted here. Add the record the page shows. The certificate in use serves until it ends. After you deleted a project, its records lead nowhere: a new project shows a target of its own.
- **The domain does not use the name servers of its zone here.** The zone was added before the domain was changed over, or the domain has moved away since. Set the name servers that the page shows where the domain is registered, or add the CNAME record, if the page shows one. The portal orders nothing until then.
- **The authority did not find the proof in the DNS of a domain.** The authority asks the name servers that the domain has in public. Look whether they are those of the zone or the token's domain, and whether you changed them just now: that can take a day to be seen everywhere. If the zone here is not used any more, delete it, and the page shows the other ways. Then choose **Renew now** or **Try again**.
- **A DNS token may not change its records.** The token of a connected domain can still read it and not write. Give it the right *Zone, DNS, Edit* at Cloudflare and choose **Prove writing** beside it, or add a CNAME record. The portal finds this out before it orders. When the right went only minutes before, one try fails first, and the row shows the same reason. Until you mended it nothing more is ordered, and the certificate in use serves.
- **The zone takes no record.** The row says why, for example another CNAME record at that name, or an NS record that hands this part of the domain to other name servers. Mend it in the zone.
- **A name is not that of a server or load balancer of this project.** Names below that ending are given out by your provider. A certificate is possible for exactly the name one of yours has, and not for a wildcard below it. Take any other name out.
- **CAA records do not let the authority issue it.** Your domain names the authorities that may. Add the line the page shows. The portal looks again every few minutes.
- **The load balancer takes no change and says that the portal was away.** After a longer stop of the portal it first asks the authority about the certificate. That takes a minute or two, and what is in service stays. What you saved meanwhile arrives within five minutes after that.
- **The authority wants the certificate replaced at once.** It does so with one that it revoked. After a stop of the portal the load balancer then takes no change until the new one is there. The row says what that waits for; to change the load balancer before, take the certificate off its listener, or **Replace** it with files of your own.
- **The portal gets no certificates from this authority now.** Your provider turned that off. The certificate serves until it ends, and nothing renews it: **Replace** it with files of your own in time. If your site offers another authority, you can also save the certificate once under **Names**: the portal then gets it from there.
- **Not publicly trusted.** The certificate in use is of a test authority, and browsers refuse it. The note goes when one of a public authority has taken its place, not when you ask for that.
- **The certificate is revoked, and may still be in use.** See [When a key may have leaked](#when-a-key-may-have-leaked). It is put into service nowhere any more, as one that has ended, and the load balancer takes no change until the new one is there.
- **The certificate ended.** It is put into service nowhere any more, and a load balancer whose listener names it takes no change. Renew it, or take it off the listener. Until then the load balancer serves what it has, and its status goes on saying how its VMs are: `active` beside this message means that they are in order and only a change waits. `degraded` or `down` means that something is wrong with one, and the page says what: the portal starts a VM that stopped, and puts anything else right only when the certificate is there.

While your project is suspended, its certificates are renewed, and the load balancers get them when it is active again.

**DNS tokens** at the end of the page belong to your project. Choose **Add token** and, if there is a choice, your DNS provider. Read what the key can reach before you enter it. The badge says whether the provider was tested against a fake API only or when it was proven live. The provider guide shows which rights to grant. For Cloudflare, make an API token for one domain with *Zone, DNS, Edit* and *Zone, Zone, Read*.

- **Certificates only** means the portal adds and removes TXT values at challenge names. If your provider replaces the whole TXT record set without checking for changes, an edit at the same TXT name during a check, issue or renewal can be lost. For providers that also support [connected zones](/docs/guides/dns), everyone who may manage resources in your project can edit a connected zone here.
- **Seen** means the token listed the domain. **Writing was proved** means a test value was written and removed at one name. The page shows the last such name when known. It does not prove that the token can write everywhere in the domain.
- Tokens are stored encrypted and never shown again. **Replace** keeps the provider and asks for all the fields again. Deleting a token here does not revoke it at the provider. If a certificate needs it for renewal, replace it or first set up another proof. Storing, checking and deleting tokens needs the permission `project:cloud_resource:api_access`.

### When a key may have leaked

Somebody who has the private key of your certificate can pose as your site until the certificate ends, also after you renewed it. So it has to be revoked: its authority then declares it invalid.

**A certificate that the portal got:** choose **Revoke** beside it on the **Certificates** page. The portal gets a new certificate with a new key, and you choose when the old one goes:

- **Renew and revoke** waits until every load balancer was seen with the new certificate, so that your site stays up. It waits for 24 hours at most. After that the old one is revoked all the same, also when the new one could not be issued: if the portal cannot get one at the moment, the form says why.
- **Revoke now** does not wait. The form lists the load balancers that still serve the old certificate. Clients that check for revoked certificates refuse the connection to those until they have the new one, usually for a minute or two.

A box above the table says how it stands: which load balancers are still missing and when the old certificate is revoked at the latest. A load balancer can be on that list although it does not use the certificate: one that has not taken its last change yet may still serve what its listeners named before. **Revoke now** in the box ends the wait. When the authority does not answer, the portal asks again until it does.

Every certificate that the portal got under this name before is revoked too, as far as it has not ended. It cannot be undone, and deleting the certificate or the project does not take it back. If you want to use files of your own instead, choose **Revoke** first and **Replace** after that.

While your project is suspended, you cannot revoke a certificate. A revocation that you asked for before goes on.

**A certificate that you uploaded** cannot be revoked here. Ask the authority that issued it, and **Replace** it with a new one that has a new key.

### Replace a certificate

Before a certificate expires, choose **Replace** beside it on the **Certificates** page and give the new chain and its key. The certificate keeps its name, and you change no listener: every load balancer that uses it gets the new one by itself, usually within a minute. Open connections are not closed; new connections get the new certificate.

- **Used by** says how far it is, for each load balancer. Nothing beside the name means that every VM of the load balancer was seen with the new certificate. **Being loaded** means that it is on its way. **Confirmed on some appliances** means that one of the two VMs was not seen with it yet, or is down, and **Not confirmed** that none was. Another change of the load balancer that waits there shows the same way; the reason below it says which it is.
- The platform tries again by itself, for two minutes at once and then about every five minutes, until every VM of the load balancer was seen with the new certificate. The later tries run unless your provider turned the platform's maintenance jobs off. To not wait for the next try, choose **Replace** again with the same files, or save any change of the load balancer (**Save configuration** is available once you changed something): both load what is missing, and a VM that has it already is left alone. For a certificate that the portal renews, only the second does that: **Replace** ends its renewals.
- A certificate that is expired, not valid yet or a certificate authority's own is refused here, since your clients would get it a moment later. A certificate you signed yourself counts as an authority's when it was made without the extension `basicConstraints=CA:FALSE` (`openssl req -x509` does that). Make it again with the extension, or upload it as a new certificate, put it on the listeners and delete the old one.
- When the new certificate is not valid for a name the old one had, the page lists the names and asks you to confirm. Clients that ask for such a name refuse the connection afterwards. If somebody else replaced the certificate in the meantime, the page asks again with the names of now.
- While your project is suspended, a certificate cannot be replaced.

A certificate that a listener still uses cannot be deleted. Deleting one does not revoke it.

### Where your private key is kept

- It is stored encrypted in the platform's database and no page or API call shows it again: keep your own copy.
- It is written to your load balancer's appliances, in a file only the system administrator of that VM can read. You cannot log in to an appliance, snapshot it or back it up.
- Your provider's operators can reach it: a backup of the platform holds the encrypted key and, next to it, the key that decrypts it, and a backup or snapshot of an appliance VM made on the virtualisation host holds the file itself. This is the same trust you place in the provider for the disks of your servers.
- Deleting a certificate removes it from the database; the appliances drop its file when their configuration no longer names it. Copies in backups made before stay until those backups are deleted.

## UDP

A load balancer with high availability also takes **UDP** listeners; one that runs on a single VM does not, and says so when you try. A UDP listener forwards to a UDP pool, and the same port number can hold a TCP listener and a UDP listener side by side (DNS on 53, for example).

- **Your servers see the load balancer's address, not the client's.** Each datagram reaches a server from the private address of the appliance that carries the traffic. There is no PROXY protocol for UDP, so nothing passes the client's address on.
- **Spreading traffic** works as for TCP: round robin, least connections or by source address, with the servers' weights. **Session persistence** by source address keeps a client address on one server until it has been silent for the time you set (three hours when empty).
- A UDP listener's **connection limit** counts per server, not for the listener as a whole: with a limit of 1000 and three servers, up to 3000 clients are served at a time. It has no idle timeout, and a UDP pool has no connect or server timeout.
- **After a failover** of the load balancer the other appliance spreads the clients afresh, so a client may reach another server than before. With traffic spread by source address it is the same server as long as both appliances see the same servers up.
- A UDP listener whose servers are all down answers "port unreachable". A datagram for a UDP port without a listener, or for a listener whose pool has no server at all, gets no answer.
- **A client may send before its listener exists.** A client that already sends to the address when you add the UDP listener for its port is answered from its next datagram on.

### Checking UDP servers

UDP has no connection to open, so the checks are different, and it matters which one you choose:

- **UDP datagram** (the default) sends a datagram to the server's port every 5 seconds and pings the server. A server that is stopped or unreachable leaves the pool in about 10 seconds. **A server that runs with nothing listening on the port is often not taken out**: the only sign is the "port unreachable" message the server sends back, and a server under traffic sends only a few of those per second. A server whose firewall drops packets in silence is never taken out.
- The datagram holds **random bytes** unless you give a **payload**, so your service receives junk every few seconds and should ignore it. Give a payload (as hexadecimal digits, `70696e67` for `ping`) that your service understands.
- **Require a reply** is the real check: a server is up only while it answers the payload, and a closed port is seen within about 12 seconds. Use it whenever your service answers something.
- **TCP connection** or **HTTP GET** check another side of the same service, on the **check port** you name: the TCP port of a DNS server, a health endpoint next to a game server.
- **None**: no check, every server always gets traffic.
- **Every**, **Timeout** and **Down after** work as for TCP (5 seconds, 5 seconds and 3 checks when empty; **Down after** is 2 at least). There is no **Up after**: a server is back at its first good check. A server you add gets no traffic until its first good check.

## Let the traffic in

The load balancer reaches your servers from its private addresses (one per VM; a replace gives new ones). The `default` security group already allows that. If a server uses other groups, open its port to the load balancer's network, for UDP when the pool is a UDP pool. The default check of a UDP pool also pings the server: let ICMP echo in from the load balancer's network as well, or the server never enters the pool (a check with a required reply, a TCP check or an HTTP check sends no ping).

From a [connected private network](/docs/guides/networks#connect-two-networks), use the load balancer's public address. A backend server must be on the load balancer's own network, not on the peer network.

## Health

Every server of a TCP or HTTP pool is checked every 3 seconds, by default with a TCP connection to its port (a UDP pool's checks are described under UDP above). Two failures take a server out, two successes bring it back. The page shows each server's state as `up` or `down`. A pool can check differently:

- **HTTP GET** or **HTTPS GET** on a path you choose: any 2xx or 3xx answer is healthy. The HTTPS check speaks TLS to the server and does not verify its certificate.
- **TLS hello**: the server is healthy when it answers a TLS hello with TLS. Use it for a TCP pool whose servers end TLS themselves. It does not look at the certificate.
- **None**: no check. Every server always gets traffic and reads `no check`, also one that was down before you chose it; use it only when a check would disturb the service.
- On **another port** than the one traffic goes to.
- With your own figures: how often (**Every**, 1 to 300 seconds), how long a server may take to answer once the check is connected (**Timeout**; with one set, the connection itself must come within the pool's connect timeout), and how many checks in a row bring a server back (**Up after**) or take it out (**Down after**), 1 to 10 each.

If you delete a server that is in a pool, it stays listed as `gone` and receives no traffic until you remove it.

## While a project is suspended

The load balancer's VMs are paused with your servers, so it serves nothing and its configuration cannot change. You can still delete it. It comes back by itself when the project is resumed.

## Delete one

**Delete** removes the VMs and their disks and gives the address back. Your servers are not touched. You cannot delete its VMs or its address on their own, stop them, add a volume to them or make an image of them: change or delete the load balancer instead. While it is first being created, **Delete** asks you to try again a moment later.

Nothing updates the software on a running load balancer by itself. With high availability, press **Replace appliances**. A load balancer on one VM has no replace: create a new load balancer and delete the old one; the new one gets a different address.
