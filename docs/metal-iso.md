# Metal: install a rented server from your own ISO

A customer of a project that the operator allows can install a [rented physical server](metal-delivery.md#self-service-for-customers) from an ISO of their own instead of a catalog image. The installer must run **unattended**: there is no console, no screen and no keyboard. The portal inserts the ISO, starts the server from it once, waits until the installer says that it is done, takes the ISO out and starts the server from its disk.

Tested with a simulated engine and database only. No model of a real management controller (BMC) is qualified. Try one server of each model before you allow a project.

## Install a server

**In the portal:** on **Physical servers → Order server** choose the image **Your own unattended ISO**. The server's page then shows the values for the answer file and the finish URL, takes the ISO (a URL with its SHA-256, or a library upload) with **Send ISO**, shows until when the portal waits, and has the button **Installation finished**. It needs the permission to manage cloud resources.

The same with the API:

1. **Order** with the image `iso` (`POST /baremetal`, [API](api.md#physical-servers)) and without an SSH key. The server and its address are held, `step` is `waiting_for_iso`, and nothing is charged. An order whose ISO does not come within 24 hours is returned, but not while the portal downloads it. A class with GPUs is refused: its cards are checked before the delivery, which needs an [approved image](metal-delivery.md#gpu-machines).
2. **Read** `GET /baremetal/{server}/iso`:

   ```json
   {"data": {"finishUrl": "https://api.example.com/api/v1/metal/installed/…", "ip": "10.0.0.10", "gateway": "10.0.0.1", "cidr": "10.0.0.0/24", "dns": ["192.0.2.53"], "mtu": 1450, "serviceId": "…", "deadline": "2026-12-31T18:00:00Z"}}
   ```

3. **Build the ISO** with an answer file that follows the [rules below](#rules-for-the-answer-file).
4. **Send it**, one of the two:
   - Upload it to the [ISO library](customer-iso.md) with the browser, then `POST /baremetal/{server}/iso` with `{"mediaId": "…"}`. The portal keeps the copy that a physical server needs for 24 hours after the last part of the upload. A library ISO that came from a URL has no such copy.
   - `POST /baremetal/{server}/iso` with `{"url": "https://…/my.iso", "sha256": "…"}`. The portal downloads the file before it answers, so the request can stay open for many minutes: give your client a long timeout. If the request is cut off, the download goes on: `step` changes from `waiting_for_iso` to `checking` when the file was good. Send it again only if that does not happen. A digest that does not match is a `400` and the server is not touched. The URL is not stored, so a signed one is fine.
5. **Follow** `step`: `checking`, `connecting`, `inserting_iso`, `running_installer`, `starting`. Then `state` is `delivered` and the charge starts.

`DELETE /baremetal/{server}?name=<name>` cancels at any step. While the install engine still copies the ISO, the return waits for that. An installation gets its ISO once: to try another one, return the server and order again.

### Rules for the answer file

- **Set the static address** from step 2, with gateway, DNS and MTU. The network has no DHCP.
- **Take the network card that has a link.** The server can have more cards than the one that is connected. In Kickstart that is `--device=link`; in Ubuntu autoinstall let `early-commands` find the card with a link (`/sys/class/net/*/carrier`) and write its name into the network section.
- **Call the finish URL as the last action, then wait.** Write everything to disk first, because the power is then cut:

  ```sh
  sync
  until curl -fsS -X POST "$FINISH_URL"; do sleep 5; done
  sleep 86400
  ```

  In Kickstart put this at the end of `%post`, in Ubuntu autoinstall at the end of `late-commands`.
- **Do not reboot and do not switch off.** A reboot can start the installer a second time, which wipes the new system. A server that switches itself off before the finish URL was called stays off, and the installation fails after its 6 hours. If its system is complete, use `POST /baremetal/{server}/installed`: the portal starts the server from its disk only after the finish URL or this call.
- **Make the disk bootable by UEFI** on the disk that the server starts from. The ISO is gone at the next start.
- **Put your SSH key into the installed system.** The portal cannot add one and cannot reset a password.
- **Leave out secrets** that you would not send over the operator's management network. The ISO crosses it, and a copy can stay on the install engine, see [below](#the-copy-on-the-install-engine).

An installer that cannot make the call: use `POST /baremetal/{server}/installed` when you know that it is done, for example because you can reach its SSH server.

### What a delivery proves

The server started from its disk, and its network path works in both directions. It does not prove a login, and nobody looked at a console. An installer that reports success too early is delivered as it is, or fails when the server does not answer from its address within 30 minutes.

The installer has **6 hours**. After that, or after any failure, the server is switched off and quarantined, `state` is `failed` and nothing is charged. Return it to free your limit.

If the project is suspended while the installer runs, the installation fails in the same way: the server is switched off and disconnected. An installer that was cut off cannot go on, so return the server and order again when the project is active.

## Allow it, for operators

1. [Rental self-service](metal-delivery.md#self-service-for-customers) works with a catalog image.
2. The Proxmox provider of the site offers [server media](customer-iso.md#set-up-the-provider) with URL imports, browser uploads or both. The API has its staging volume, and every API replica mounts the same one.
3. Set `rental.isoBaseURL` in the [site file](metal-a.md#site-file-wire-and-engine): the origin where the install engine reaches this API, without a path. Restart the API. Without it the image is not offered. Let running installations end before you remove it: one whose ISO is not inserted yet then fails, and one whose installer is not done cannot report its end and fails after its 6 hours.
4. Let the engine reach it. With the Helm chart of the [Ironic package](ironic-packaging.md), set `isoServer.cidr` and `isoServer.port`. With Compose, route and allow it from the install or BMC network. An `https` origin needs a certificate that the CA in the engine's `agent-tls/ca.crt` signed.
5. The installer must reach the public API address (`finishUrl`) from the project's network, and trust its certificate.
6. Allow the project: `PUT /admin-api/v1/metal/projects/{id}/limit` with `{"max_machines": 1, "iso": true}`. `false` takes it back for new installations. Leaving `iso` out does not change it. `GET /admin-api/v1/metal/projects` and the console page **Physical servers** show which projects are allowed.

### How the ISO is served

`isoBaseURL/api/v1/metal/iso/<token>.iso` answers `GET` and `HEAD`, also by `Range`. There is no listing. The token has 256 bits, belongs to one rental and works only from the moment the ISO is inserted until the server is switched off again. A cancelled or failed installation ends it at once, also after a restart of the API. The finish URL has a token of its own. Redact both paths in the logs of your proxy, as the API does in its own.

The file stays in staging while an installation needs it and counts against `stagingGiB` and the project's quota. An ISO that was fetched for one server does not appear in the library, and is removed within about ten minutes after its use. A library upload of an allowed project keeps its staging space for up to 24 hours after it is ready: set `stagingGiB` for that.

### The copy on the install engine

The pinned Ironic release downloads the ISO and gives its own copy to the BMC, although the portal asks for the direct link. Plan space on the engine's `media` volume for one ISO per machine, and for Ironic's download cache.

**Ironic does not delete that copy when the ISO is ejected.** It stays under `html/redfish/cdrom-<node uuid>.iso` until the next ISO for the same machine replaces it, and the media listener serves it without a login to anyone on the BMC network who knows the node UUID. Keep that network closed, as the package requires. To remove copies that no installation uses, run this on the engine's media volume, for example daily (an installation is over well within a day):

```sh
find html/redfish -name 'cdrom-*.iso' -cmin +1440 -delete
```

### Steps of the job

The operator sees these steps in [`maintenance`](metal-delivery.md#rental-stock-setup), after `install_inspect`:

| `step` | What happens |
| --- | --- |
| `install_iso_power_off`, `install_iso_clear` | The BMC confirms that the machine is off and every virtual drive is empty. |
| `install_iso_disconnect`, `install_iso_attach` | The port VM on the service network is deleted, and one on the project's network opens. The installer never sees the service network. |
| `install_iso_insert` | The engine inserts the ISO as `cdrom`. Only a drive that the BMC reports as filled counts. At most 2 hours, three tries. |
| `install_iso_boot` | Boot device `cdrom` for one start, then one power-on. |
| `install_iso_run` | Waits for the finish URL or the customer's word, at most 6 hours. Fails when the project is not enabled any more. |
| `install_iso_end`, `install_iso_eject` | Power off, eject, boot device `disk`. The drives must be empty. A Lenovo server gets no boot device: it follows its UEFI boot order, because its general disk entry goes past the boot loader of the installed system. |
| `install_iso_start`, `install_iso_first_boot` | One power-on. The leased address must answer. |
| `install_iso_adopt` | The engine takes the machine over as installed, without writing to it. Then the delivery is recorded and the charge starts. |

The return is the one of [every rental](metal-delivery.md#return-of-a-rental).
