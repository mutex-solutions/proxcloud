# Object Storage Buckets

Object storage holds unstructured data — backups, media, artifacts, static assets — in S3-style buckets rather than on a disk attached to a server. You'll find it under **Storage → Object storage** in the sidebar.

## Buckets

A **bucket** is a flat container for objects (files), each addressed by a key. Create a bucket, then upload objects into it. Because object storage is reached over an API rather than mounted like a volume, it suits data that many clients read and write independently, that needs to scale without provisioning disks, or that you want to serve directly.

Buckets are stored on S3-compatible object storage (Ceph RGW or RustFS) that your operator connects to the platform. Website hosting and object-count quotas appear only where the backend offers them.

The size and the number of objects shown for a bucket follow the store with a delay. The platform normally reads them every 15 minutes, and some stores count new uploads later than that. After a restart of the store the last size can stay for some minutes, on a large store for hours, until the store has counted its buckets again. Storage is billed by this size.

Your operator may also charge for requests and for data downloaded from your buckets. Such a charge is added once a month, after the month has ended, as a line for each bucket on that month's bill. Ask your operator whether it applies to you and at which rates.

> **Bucket names are globally unique.** A name is shared across the whole platform (just like Amazon S3), so if a name is already taken you'll need to choose another. On a RustFS store a few names, such as `assets`, `static`, `api` and `admin`, are reserved and refused.

## Working with objects

Within a bucket you upload, download, and delete objects, and organise them into folders. Buckets present an S3-compatible surface, so existing S3 tooling and SDKs work against them without change.

Deleting an object removes that one object. Deleting a folder removes everything in it. An object and a folder can have the same name; each has its own row and is deleted on its own.

## S3 access keys

The project dashboard lists the S3 endpoint and signing region for each available object store when you have API access. It does not request your access keys. If several stores are listed, the S3 access keys page shows credentials for the default store only. Use the endpoint and region shown next to those keys.

Under **Storage → S3 access keys** you'll find your project's **S3 credentials** — an access key, a secret key, an endpoint, and a region. Use them with any S3 client: [Connect a client](#connect-a-client) has working settings for the AWS CLI, boto3 and rclone.

The project credentials have full access to every bucket in the project. Treat the secret key like a password. You can **rotate** it at any time — a new key is issued and the previous one stops working immediately, so update anything that used it. If a rotation ends with an error that asks you to rotate once more, the old key may already have stopped working: rotate again and use the key you get then.

### Additional keys for apps and teammates

You can also create **additional access keys** scoped to specific buckets — hand one to a backup job, a CDN, or a teammate without sharing the project credentials. A new key has **no access until you grant it a bucket**: open a bucket's **Settings → Access** and grant the key **Read**, **Read & write**, or **Full control**. Revoke it there too. Each key has its own name: a name that is in use is refused, and the key that holds it keeps working. Additional keys can be rotated and deleted independently, and deleting one removes its access from every bucket.

Choose **Create key** once. The console ignores repeated clicks while that request is pending. If the connection drops, refresh **Additional keys** and check for the name before submitting again.

## Connect a client

Replace the endpoint, region, keys and bucket name with your own. Create the bucket in the console first.

### AWS CLI

```bash
export AWS_ACCESS_KEY_ID=your-access-key
export AWS_SECRET_ACCESS_KEY=your-secret-key
export AWS_DEFAULT_REGION=your-region
export AWS_ENDPOINT_URL_S3=https://your-s3-endpoint

aws s3 cp ./file.txt s3://my-bucket/
aws s3 ls s3://my-bucket/
tar cz ./folder | aws s3 cp - s3://my-bucket/folder.tar.gz
```

### Python (boto3)

```python
import boto3
from botocore.config import Config

s3 = boto3.client(
    "s3",
    endpoint_url="https://your-s3-endpoint",
    aws_access_key_id="your-access-key",
    aws_secret_access_key="your-secret-key",
    region_name="your-region",
    config=Config(s3={"addressing_style": "path"}),
)
s3.upload_file("file.txt", "my-bucket", "file.txt")
s3.download_file("my-bucket", "file.txt", "copy.txt")
```

### rclone

Put this in `rclone.conf` (`rclone config file` prints where it is):

```ini
[mystore]
type = s3
provider = Other
endpoint = https://your-s3-endpoint
access_key_id = your-access-key
secret_access_key = your-secret-key
region = your-region
upload_cutoff = 50M
no_check_bucket = true
```

```bash
rclone copy ./folder mystore:my-bucket/folder
rclone check ./folder mystore:my-bucket/folder
```

`upload_cutoff` makes rclone send files above 50 MiB in parts. `no_check_bucket` stops it from trying to create the bucket.

### If something fails

- **An upload fails with `An error occurred ()` or a plain 400.** Your operator's S3 gateway is older than your client. Set `AWS_REQUEST_CHECKSUM_CALCULATION=when_required` in the environment, or `request_checksum_calculation = when_required` in `~/.aws/config`, and try again. Newer gateways do not need it, and it does no harm there.
- **`EntityTooLarge`.** The operator limits the size of one request, often to 64 MiB. Larger objects must be sent in parts below that size. The AWS CLI and boto3's `upload_file` do this on their own; `put-object` does not.
- **`AccessDenied` for one object, although the key has access.** On some platforms a name cannot contain a backslash or the text `%2f`, `%5c` or `%00`, or have `.` or `..` between slashes. On older ones it cannot have a percent sign at all. Give the object another name.
- **The bucket's page says `Could not load objects`.** The portal could not read the bucket. This does not mean that the bucket is empty: do not upload the files again or delete the bucket. Press **Retry objects**. If the message tells you to rotate the project's S3 key, open **Storage > S3 access keys**, rotate the key, and try again. Programs that use the old key need the new one.\
  **Tiếng Việt:** Nếu trang của bucket báo `Could not load objects`, cổng quản trị chưa đọc được bucket. Điều này không có nghĩa là bucket trống: đừng tải lại các tệp và đừng xóa bucket. Hãy bấm **Retry objects**. Nếu thông báo yêu cầu đổi khóa S3 của dự án, hãy mở **Storage > S3 access keys**, đổi khóa rồi thử lại. Các chương trình đang dùng khóa cũ cần được cập nhật khóa mới.
- **`503 SlowDown`.** The store is overloaded. S3 clients retry with backoff when they can resend the request. Lower concurrency if retries run out. `429 SlowDown` instead means the gateway is limiting requests from your address.\
  **Tiếng Việt:** `503 SlowDown` nghĩa là kho lưu trữ đang quá tải. Nếu gửi lại được yêu cầu, trình khách S3 sẽ tự thử lại sau những khoảng chờ tăng dần. Nếu đã hết số lần thử, hãy giảm số yêu cầu đồng thời. `429 SlowDown` nghĩa là gateway S3 đang giới hạn yêu cầu từ địa chỉ của bạn.
- **New connections are closed at once while others work.** The gateway limits how many connections one address holds, and all clients behind one NAT address share that number. Lower the client's concurrency, or run fewer clients at the same time.
- **A certificate error.** Your operator may use a private certificate authority. Ask for its CA file, then set `AWS_CA_BUNDLE=/path/to/ca.pem` for the AWS CLI and boto3, or pass `--ca-cert /path/to/ca.pem` to rclone.
- **The host name `my-bucket.your-s3-endpoint` is not found.** The client puts the bucket in the host name. Switch it to path-style addressing.

## Bucket settings

Open a bucket's menu and choose **Settings**:

- **Versioning** — keep previous versions of every object, so an overwrite or delete is recoverable. Old versions keep counting toward the storage you're billed for; once enabled, versioning can be suspended but not fully turned off.
- **Object lock** — protect objects from deletion for a retention period (write-once-read-many). This can only be chosen **when the bucket is created**, and it turns on versioning. A bucket cannot be deleted while objects are in it. **Deleting the whole project deletes locked objects too**, whatever their retention: the time in which you can cancel a scheduled deletion is what protects them.
  If you set `COMPLIANCE` retention yourself with an S3 client, nobody can delete the object before it ends, and the project's deletion waits for that.
- **Quota** — cap a bucket's size and/or object count.
- **Lifecycle** — automatically delete objects after a number of days, optionally by key prefix. Adding or removing a rule keeps the other S3 rules intact. The table shows prefixes and expiration days, not every filter or action. Use an S3 client to inspect or change rules with tags, size limits, transitions, dates or delete markers. If the portal cannot recognize a filter, it refuses to save that rule rather than risk deleting more objects.
- **Policy** — advanced: paste a raw S3 bucket policy for fine-grained rules.

## Public buckets and static websites

By default a bucket is private — only your keys can read it. You can make a bucket's objects **publicly readable**, or serve it as a **static website**.

Enabling a website turns the bucket into a public site served at its own address (`your-bucket.your-website-domain`), with an index document (e.g. `index.html`) and an optional error document. **This makes every object in the bucket readable by anyone on the internet** — the toggle says so, and disabling it removes the statement that did it. Making the bucket private also turns its website off. Don't enable it on a bucket holding private data.

### Who can use your bucket without a key

Open the bucket to see it, next to the **public access** switch. The console reads the bucket's whole policy, also statements you wrote yourself or set with an S3 client:

- **Private** — nobody can do anything without a key.
- **Public: read, list, write** — what anyone on the internet can do.
- **Custom policy, may be public** — the policy has conditions or patterns that the console cannot judge for sure, or it gives everybody something other than read, list and write. Check it yourself under **Settings → Policy**.
- **Access unknown** — the store did not answer. Try again.

Switching public access off lists the policy statements it will remove, and asks first. It removes **every** statement that gives something without a key, also your own. Access granted to your keys and `Deny` statements stay. A statement that names both everybody and one of your keys goes as a whole, so grant that key again. If a `Deny` in your policy also stops your own key from changing the policy, switching off fails with the error of the store. Switching public access on keeps your statements. On Ceph an object that was published with its own object ACL is not shown here.

> **If you ever set a bucket policy yourself, open that bucket once and look.** Earlier versions showed a bucket as private when only your own policy made it public, and switching public access off did not close it.

### If a page from a bucket has no cookies

Your operator can make pages that are opened from the S3 endpoint run **without cookies and local storage**. All customers' buckets share that host, and this keeps one customer's page away from everybody's sign-ins. Uploads, downloads, signed links, images and PDFs work as always. A website served from a bucket notices it:

- `document.cookie` and `localStorage` fail with a `SecurityError`, so a login or a saved setting does not work.
- The page's own files count as another site's. `fetch()`, web fonts and `<script type="module">` fail unless the answer has a CORS header that allows every origin (`*`).

You can recognize it by the header `Content-Security-Policy: sandbox …` in the answer. If you serve the site through your own CDN on your own domain, the CDN can remove that header there. Otherwise serve such a site from a server.

## When to reach for it

Prefer object storage over a [block volume](/docs/guides/volumes) when the data is file-shaped rather than a disk: think image and video assets, log and backup archives, build artifacts, or anything a web front end serves directly. Reach for a volume instead when a single server needs a real filesystem it can mount and run a database or application on.
