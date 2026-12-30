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

A token made on this page acts for the member who made it and stops when that member leaves the project. When your organization requires single sign-on of you, your tokens stop as your API tokens do, and `docker login` with a new one says `sso_required`. A token of an owner that the organization named as break-glass goes on, and so does one of a member that the rule does not cover. For CI, you can issue a [service account login](/docs/guides/project-access-tokens#run-a-job-as-a-service-account) through the project API instead. Docker keeps one login per host: if you work in two projects, log in again when you change.

## Pull in a cluster

A managed Kubernetes cluster in your project can pull without an image pull Secret after you attach it with **Use in cluster**. Pull Secrets are still available for older workers. See [Images from your container registry](/docs/guides/kubernetes#images-from-your-container-registry).

## Space

- **The quota** is one number for the project, and everything counts: images, layers and uploads that did not finish. When it is reached a push is refused with the reason. Pulls go on. **Not measured yet** on the page means that the portal has no count of what is there; the quota holds all the same. The first count comes about ten minutes after the first push: refresh the page then, and ask your operator if there is still none.
- **Delete images** on the page, tag by tag. The image goes with its last tag, unless another image still needs it: a part of a multi-platform image that you keep stays, without a tag too. An image that a function needs cannot be deleted.
- **What comes back is the space that no other image uses**, within about an hour and not at once. Layers that images share stay until the last of these images is gone.
- **An image without a tag is deleted once its push is more than 7 days ago**, but for the parts of a multi-platform image that stays. When you push a new image under the same tag, the older one has no tag any more. It can go minutes later if it was pushed a week ago, so give an image you still need a tag of its own.
- **A push has to finish within an hour** of its first layer. On a slow line, push large images in smaller layers.

## What to rely on

The registry runs once, and its images have no copy on another host. While it is away, pushes and pulls fail, and containers that run go on. Do not keep the only copy of an image here: be able to build it again.
