# Mail server

Mail server gives one domain mailboxes, aliases and webmail. Proxmox Mail Gateway checks incoming mail on one server; Mailu stores the mail on the other. You pay the usual prices for two servers, two disks and two public addresses. The app itself costs nothing. The install form estimates the monthly cost under **What will be made**.

## Install

1. Open **Platform → Apps** and press **Install** on **Mail server**. If you do not see it, ask your operator whether it is offered in your location.
2. Enter your **Domain** and **First mailbox**, the part before `@`. The first mailbox is also the administrator. Leave **Outgoing mail** on `direct` to request your operator's permission, or choose `relay` if you already have a mail relay.
3. Check **DNS records and certificate** and press **Install**. If the form asks you to review new records or prices, read them and press **Install** again. The app page shows the steps; you can leave it open or come back later. If the log of a failed install says that the server cannot look up public names or that its resolver gets no answer, ask your operator to allow outbound DNS from both servers, then try again.
4. When **Webmail** appears under **Links**, use the full address of the first mailbox and the password under **Logins → Show**. Change that password at the first login. It gives access to all mailboxes.

## If your domain already receives mail

The portal does not change your mail records until both new servers are set up, checked and open. **Choose a gateway name that does not receive mail today.** If your MX points to `mx.example.org`, open **Advanced** and change **Name of the mail gateway** to a different host, such as `mx2.example.org`. If it points to `mail.example.org`, use a different host for **Name of the webmail** too. Taking over an existing MX target could redirect incoming mail before you are ready to switch.

Review each DNS conflict. For a zone managed here, **Replace** lets the portal replace the record shown. You can leave it unchecked at install and press **Replace** next to the record under **Left for you to do** later. Replacing MX switches new mail to the new gateway once the other records are ready; senders with cached DNS may use the old server for a while. Old messages stay at your old provider. Review SPF as well: the domain should have one SPF record, not two.

## If your DNS is managed elsewhere

The portal cannot write your records there. If the certificate is **Waiting**, copy the requested certificate record to your DNS provider first. When both servers are ready, copy the remaining records from **Left for you to do**, using the shown name, type and value. Change MX last, after the gateway address and other records work. The portal checks the records again. Keep the certificate validation record if the app asks for it for renewal.

## Permission to send directly and reverse DNS

The app asks your operator to allow the gateway to send on port 25. **Outgoing mail** on the app page shows whether the request is waiting, refused or allowed. The decision does not hold up webmail or incoming mail. Until direct sending is allowed, mail sent this way waits in the gateway: it sends a delay notice after four hours and returns undelivered mail after five days. If permission is refused, choose a relay in **Settings**.

For direct sending, ask whoever manages reverse DNS for the gateway address, usually your operator, to set its PTR record to the gateway name. Copy the **Address** and **Reverse name** from the app's checklist. When DNS shows the matching name, the check is done. A matching reverse name helps delivery but does not guarantee it.

## If the mailbox server is off

While the gateway is up, it accepts and queues incoming mail for recipients it checked within the last hour, for up to five days. For other recipients it replies with a temporary error and the sender's server is asked to try again. The outage does not cause an immediate permanent refusal.

## Send through a relay

In **Settings**, set **Outgoing mail** to `relay`. Enter **Relay**, **Port of the relay**, **User at the relay**, **Password at the relay** and **SPF entry of the relay**, then press **Save**. Use port `587` or `2525` with STARTTLS, not port `465`. Get the SPF entry from the relay provider. If you manage DNS elsewhere, apply any resulting SPF change there too. You do not need the operator's permission for direct sending when you use a relay.

## Connect a mail program

Use **Name of the webmail** as the server for both IMAP on port `993` and authenticated SMTP on port `465`. Use SSL/TLS from the start for both. Sign in with your full email address and mailbox password. Port `465` here is for your mail program, not for an outgoing relay.

## Add mailboxes and aliases

Open **Mailboxes and aliases** under **Links** and sign in to Mailu with your administrator mailbox. Create mailboxes for people who need their own inbox, or aliases for addresses that should deliver to an existing mailbox.

The installation creates `postmaster` and `abuse` as aliases of the first mailbox. Other mail servers write to these addresses about problems, so keep them if you can. If you delete one, it stays deleted and the app keeps working.

## Let other services send as your domain

A newsletter service or other provider that uses your domain in its visible From address needs valid DKIM for your domain, or passing SPF with an envelope sender in your domain. A signature under only the provider's own domain is not enough. The gateway refuses forged mail from your domain, and recipients elsewhere may refuse it too.

If a sender you know gets caught by the gateway's filter, check their authentication first. In **Settings → Advanced**, **Always accept mail from** takes space-separated envelope addresses or domains for exceptions, such as `name@example.com` or `example.com`. A domain stands for every sender at it, but not at its subdomains. Write it without an `@` in front. Use specific senders you trust. This setting applies only to your gateway; it cannot make another provider accept your mail.

## Set DMARC policy

1. Start with **Settings → Advanced → DMARC policy** set to `none`. Providers send their reports to `postmaster`. The installation creates this alias; create it again if you deleted it. If DNS is elsewhere, publish the DMARC value shown by the app at `_dmarc` for your domain.
2. Review reports for a few weeks. Make sure normal mail and mail from every service you use pass with SPF or DKIM aligned to your From domain.
3. Choose `quarantine`, press **Save**, and watch for legitimate mail being sent to spam. If you manage DNS elsewhere, update the record there after each policy change.
4. Choose `reject` once legitimate sources consistently pass. This asks receiving providers to reject mail that fails DMARC.

## Find spam

Suspicious mail that the gateway accepts goes to **Junk** in webmail and your mail program. There is no separate quarantine inbox to check. Viruses and mail that meets the gateway's rejection rules are refused during delivery. If the virus scanner cannot check a mail, the gateway does not deliver it: the sender's server gets a temporary error and is asked to try again.

## Back up and update

From the app's **Servers** section, choose **Open the server** on the `mailbox` row. In **Backups**, choose **Create backup** and wait for it to finish. Backups are manual. Only your operator can restore an app server; after they restore it, press **Repair** on the app page.

Back up before pressing **Update to** on the app page. There is no rollback to the previous app version. Webmail and delivery to mailboxes may be interrupted during the update.

## If your project is suspended

Both servers are off. The sender's server will usually retry for a few days, then return the message to the sender if it still cannot deliver.

## Test delivery

Send a message from **Webmail** to an address outside your domain and reply from there. If the outgoing message has not arrived after ten minutes, check the recipient's spam folder, your own delay or bounce messages, the **Outgoing mail** decision and the reverse name. Even with permission, your location's provider may block port 25. If direct sending is blocked, use a relay. Large providers may put mail from a new address in spam for weeks; correct DNS and a successful test do not guarantee delivery.

## Delete or install again

**Delete** on the app page permanently deletes both servers, their backups, all mailboxes and their messages. Save what you need first. If your DNS is elsewhere, remove the listed records there, especially MX. Otherwise senders will keep trying to deliver to an address you no longer control. Type the app name and press **Delete** to confirm.

The two addresses stop being billed on release, but still count against your quota until public DNS has stopped pointing to them for 24 hours. To install again for the same domain, use different gateway and webmail names, or remove the old MX and wait for cached records to expire before reusing its target.
