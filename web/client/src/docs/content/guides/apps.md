# Apps

An app is ready-made software on a server of your own. You fill in one form and press **Install**. The portal creates the server, its public address, the firewall rules, the certificate and the DNS records, sets up the software, and shows you the link when the app answers.

Find them under **Platform → Apps**. The entry shows when your operator offers an app, and stays for as long as your project has one. If it is missing, ask your operator.

See [Mail server](/docs/guides/mail) for setting up mailboxes or moving an existing mail domain, and [VPN access to project networks](/docs/guides/vpn) for reaching your networks from outside.

## Install an app

![The form to install an app, with what will be made and its price](/docs-img/app-install.png)

1. Under **Install an app**, press **Install** on the app. A card says so when a location cannot take the app, and why.
2. Give it a **Name** and fill in the fields of the app. **Location**, **Network** and **Public network** show only when there is more than one to choose from, or none.
3. Look at **What will be made** and **DNS records and certificate**. The portal checks the form each time you leave a field.
4. Press **Install**. If something is wrong, the page lists it at the top, and each line takes you to its field. If you changed a value just before, the page first shows the records and the price for it. Look at them, then press **Install** once more.

Under **Advanced** you can choose a larger size or disk for the server and an **SSH key**. The sizes cannot be changed on the app's page later, so leave some room.

The app's page then shows the steps. You can close it: the install goes on. It usually takes some minutes. The records of your domain are written last, so a failed install does not touch a website that works today.

You need the right to manage the cloud resources of the project, `project:cloud_resource:manage`. An app with a certificate also needs `project:cloud_resource:api_access`, for the install and for every later change except a delete.

### When a record exists already

The page shows what stands at the name now. Tick **Replace** if the app may take its place. Without it, **Install** still works: the record stays as it is and becomes a to-do item on the app's page, where you can press **Replace** later.

### When your domain is elsewhere

If the domain is not one of this project's [DNS zones](/docs/guides/dns), the portal cannot write its records. The app's page then lists them under **Left for you to do**, each with the name, type and value to copy. Add them where your domain is managed. The portal looks again by itself. Until the record for the certificate is there, the status is **Waiting**. If it does not come within seven days, the install stops, and you can start it again with **Try again**.

If you mistyped the name, correct it with **Settings** while the app waits.

### When you have no domain

Tick **Use a name of this cloud**, if the form has it. The portal picks a name for the app and you have no record to add. You can change to your own domain later in **Settings**.

## Logins

Passwords that the portal made are under **Logins**. **Show** reveals them for a minute, and **Hide** hides them at once. Each look is noted in the audit log, without the password. It needs the right `project:cloud_resource:api_access`.

The portal shows the password that it set up. If you change it inside the app, the page does not know.

## Change the settings

Press **Settings**, change the values and press **Save**. The app is set up again and can be away for a moment. A password field that you leave empty keeps what is stored. Some fields cannot be changed after the install, and say so.

You can change the settings of an app that your operator does not offer any more, and update it.

## Update

When the portal has a newer version of the app, its page shows **Update to** with the version number. The portal does not update an app by itself, and it cannot go back to the version before.

1. Open the server from the app's page and choose **Create backup** in its **Backups** tab.
2. Wait for the backup to end, then press **Update to** on the app's page. If the new version needs a value that you did not give before, the dialog asks for it.

## When something fails

The page says at which step it stopped. **Show log** shows what the setup printed. Press **Try again**, or **Repair** if the app was installed before. Both go on from what is there and keep your data. If a one-time secret was used up by the first try, the portal asks you for it again.

If the portal could not create a server, **Try again**, saving settings or updating the app can order a replacement. If the first request might still create a server, the app can stay **Installing** for about 25 minutes while the portal checks. You don't need to press **Try again** a second time. If the location no longer accepts new servers, the installation stops, even when it resumes automatically after a project suspension. Ask your operator when it will reopen. You can still repair an app on its existing servers.

**Tiếng Việt:** Nếu địa điểm không còn nhận đơn tạo máy chủ, quá trình cài đặt cần máy chủ thay thế sẽ dừng, kể cả khi tự động tiếp tục sau khi dự án được mở lại. Bạn vẫn có thể sửa ứng dụng trên các máy chủ hiện có.

**Repair** also helps when somebody changed the app's files on the server: it writes the app's own files, secrets and certificate again.

## Backup and restore

Back up the app's server in its **Backups** tab, as for [any server](/docs/guides/servers). If a backup blocks an install, update or repair, the portal waits for up to two hours in total. After a project suspension, the portal waits for the server to resume before continuing.

You cannot restore such a backup yourself, because it would bring back old passwords and an old certificate. Ask your operator to restore it, then press **Repair** on the app's page.

## The server of an app

The app's server is in your **Servers** list, marked with **App:** and the app's name. You can start, stop and reboot it, open its console, back it up and add a security group. You cannot resize, rename, rebuild or delete it there, or change its networks and disks: the app would stop working. Change or delete the app instead. Two apps allow less: the servers of a mail server take no security group, and the server of a VPN allows only the power actions and a reverse name.

If the server has a public address and your operator offers [reverse names](/docs/guides/servers#reverse-name), you can set, change or remove the name under **Network** in the **Public IP** panel. You cannot detach the address there.

The server accepts only the connections that the app needs. SSH is not one of them: add a security group that allows it if you want to log in.

It can reach public addresses on the internet, but not your other servers or networks, and it cannot send mail on port 25. A security group of your own with an outbound rule opens more.

## What it costs

The app itself costs nothing. You pay for its server, disk and public address at the usual prices. The form shows the sum for a month, before tax. If the price of the disk depends on where the server is placed, the form says so and shows no sum. Stopping the server does not end the charges. To end them, delete the app.

## Delete an app

**Deleting an app deletes its server, its data and the server's backups. This cannot be undone.** Save what you need first.

1. On the app's page press **Delete**. The dialog lists what goes.
2. If your domain is elsewhere, the dialog also lists the records to remove there. Note them down: the portal cannot remove them, and they would go on pointing at an address that somebody else can get.
3. Type the app's name and press **Delete**.

If a DNS record cannot be removed just now, the app stays with the status **Deleting** and keeps its address. Press **Delete** again in a few minutes.

## What the portal does not do

- It does not go back to an earlier version of an app.
- It does not update the app by itself.
- It does not let you restore a backup of an app's server: ask your operator, then press **Repair**.
