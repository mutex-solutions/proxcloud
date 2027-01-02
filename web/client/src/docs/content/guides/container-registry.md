# Container registry

If your operator offers it, **Platform → Container registry** is a private place for your project's container images. Nobody without a login of your project can push or pull there.

## Push an image

1. Open **Platform → Container registry → Access tokens** and press **New access token**. Choose whether it may only pull, or pull and push. It is shown once.
2. Run the `docker login` line that the page shows, and give the token as the password.
3. Tag and push. The page shows these lines with your host and your project's id:

```bash
docker tag my-app:1.0 <host>/<project id>/my-app:1.0
docker push <host>/<project id>/my-app:1.0
```

A token made on this page acts for the member who made it and ends when that member leaves the project, also if they are added again later. When your organization requires single sign-on of you, your tokens stop as your API tokens do, and `docker login` with a new one says `sso_required`. A token of an owner that the organization named as break-glass goes on, and so does one of a member that the rule does not cover. For CI, you can issue a [service account login](/docs/guides/project-access-tokens#run-a-job-as-a-service-account) through the project API instead. Docker keeps one login per host: if you work in two projects, log in again when you change.

## Pull in a cluster

A managed Kubernetes cluster in your project can pull without an image pull Secret after you attach it with **Use in cluster**. Pull Secrets are still available for older workers. See [Images from your container registry](/docs/guides/kubernetes#images-from-your-container-registry).

## Life cycle

**Life cycle** removes tags for you. Rules are off until you save some or add a mirror; the first run starts an hour after a change, then runs about once a day. A policy names repositories, protects tags by pattern and carries rules: remove a tag when it is older than so many days, when it was not pulled for so many days, or keep only the newest so many. The first matching policy wins, so keep a catch-all `*` below the policies for specific repositories. Only tags go: the space comes back when the registry cleans up untagged images, as under **Space** below.

- **Preview before Save** lists what would go now and why; the counts of kept and held tags cover every page. The scheduled run checks each tag again, so a preview does not reserve anything.
- Tags that your project still needs are held: what a function deployment needs, what a sandbox import uses, and what the platform writes. Runs keep the outcome per tag for 30 days.
- **We cannot see which images run in your clusters.** A pod that starts from an image on its node does not ask the registry, so such an image can look unused. Protect the tags you need for restarts and rollbacks; naming an image by digest in your YAML does not keep it here.

## Mirrors

Where your operator has turned mirrors on, the **Mirrors** tab pulls a public image into your project the first time you pull it by tag, for example `docker pull <host>/<project id>/mirror/ghcr.io/owner/app:v1`. The copy lands in your own quota, and anyone with pull access can read a cached image even after the upstream login is revoked. For Docker Hub official images include `library/`, as in `mirror/docker.io/library/nginx:1.27`. Pulls by digest never start a download. Only linux/amd64 is cached.

The default keeps a cached tag for seven days without a pull; change that under **Life cycle**, or remove all rules there to keep cached tags for good. Removing a mirror stops new copies and clears the cached tags later.

## Image reports

Every tag in **Images** has **View image report**, for its exact digest. ProxCloud does not scan images: the report shows counts only if your operator connected a report source, and otherwise none is found. A report older than 24 hours is marked **stale**. **Missing** only means no report was found for that digest — it does not mean the image is clean. Viewing a report never starts a scan.

## Space

- **The quota** is one number for the project, and everything counts: images, layers and uploads that did not finish. When it is reached a push is refused with the reason. Pulls go on. **Not measured yet** on the page means that the portal has no count of what is there; the quota holds all the same. The first count comes about ten minutes after the first push: refresh the page then, and ask your operator if there is still none.
- **Delete images** on the page, tag by tag. The image goes with its last tag, and with it the signatures and SBOMs attached to it, unless another image still needs it: a part of a multi-platform image that you keep stays, without a tag too. An image that a function needs cannot be deleted.
- **What comes back is the space that no other image uses**, within about an hour and not at once. Layers that images share stay until the last of these images is gone.
- **An image without a tag is deleted once its push is more than 7 days ago**, but for the parts of a multi-platform image that stays. When you push a new image under the same tag, the older one has no tag any more. It can go minutes later if it was pushed a week ago, so give an image you still need a tag of its own. Signatures and SBOMs attached to it follow within about a day, when the image was pulled or signed before. One that has a tag of its own stays until you delete that tag; this includes the `sha256-….sig` tags of older cosign versions.
- **A push has to finish within an hour** of its first layer. On a slow line, push large images in smaller layers.

## When you delete the project

Its images go with it. If somebody could push shortly before, the project stays in deletion for up to half an hour, because an upload may still arrive; you are not charged for the project from the moment you delete it.

**Tiếng Việt:** Các ảnh container bị xóa cùng dự án. Nếu ngay trước đó vẫn có người có quyền đẩy ảnh lên, dự án ở trạng thái đang xóa tối đa khoảng nửa giờ vì có thể còn ảnh đang được tải lên; bạn không bị tính phí cho dự án kể từ lúc xóa.

## What to rely on

The registry runs once, and its images have no copy on another host. While it is away, pushes and pulls fail, and containers that run go on. Do not keep the only copy of an image here: be able to build it again.
