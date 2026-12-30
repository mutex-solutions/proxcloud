# Managed Vault

Open **Platform → Managed Vault** in a signed-in customer session and choose a location. If no Vault is attached, the menu entry is hidden. An attachment is not proof that the service can accept data: the page waits for the project API to confirm readiness and access in that exact location. It does not try another location if the check fails.

## Enable Vault for a project

Opening the page or choosing **Check status** does not create anything. **Enable for project…** appears only when the project API confirms that namespace setup can start or safely continue here and your interactive session holds both `vault:admin` and `project:cloud_resource:manage`. A disabled Vault without this confirmation has no enable button.

Review the project, location and Vault service IDs, then choose **Confirm enable**. The console checks eligibility again before it sends one setup request. Secret and key controls stay closed until the API confirms the namespace is ready. If setup is not confirmed, select **Check Vault status** for the same location; do not assume failure or submit another request blindly. Closing the page cannot undo a request the server has already accepted.

## Save and recover a secret

1. Under **Secrets**, enter a new path such as `shop/db`. Use labels, not confidential information, for paths, field names and key names.
2. Enter a JSON object whose values are strings, then choose **Create secret**. For example, `{"user":"demo"}` is a valid field map. Creating a path never overwrites an existing one.
3. Choose **List paths**, select a path, then select a version. These lists contain metadata only. **Reveal** requests the selected version's fields; leave them hidden unless you need them.
4. To update the path, supply the complete replacement field map. If someone else changed the current version, the write is refused. Check status, reload that path, review its history and decide whether to write again.
5. **Restore as a new version** copies a live older version forward. **Soft delete** hides the selected version; **Undo soft delete** makes it readable again. Neither action destroys all history or erases backups.

## Use a Transit key

An administrator can create a named, non-exportable key. Choose an existing key to encrypt or decrypt. For encryption, supply the bytes as standard padded base64; for decryption, supply the Vault ciphertext. Base64 is not encryption: handle the encoded plaintext like the original value. Store the ciphertext in your application. Rotation advances the key version but does not rewrite data already encrypted.

Revealed values and Transit results hide after 30 seconds. Closing the Vault or hiding the browser tab clears pending drafts and results. An accepted write may still complete after you leave; inspect the history before repeating it. This page does not issue application or CLI credentials or open a native OpenBao session.
