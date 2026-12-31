### Fixed

- **Signatures and SBOMs no longer stay in a project's registry, quota and bill after their image is gone.** They now go with an image that is deleted in the portal, within about a day after the registry's own clean-up took the image, and with the project. The daily removal covers images that were pulled at least once, which signing with cosign does too; what older versions left behind is not found again and stays. What is attached to an image that is still there stays, and so does everything that has a tag, such as the `sha256-….sig` tags of older cosign versions.
- **A long pull or push with containerd before 1.7.28 no longer fails when its five-minute pass ends.** The registry now says that the pass is over, so containerd asks for a new one and goes on.
- **A registry mirror no longer stops in the middle of a large image** with a message about a wrong name or login when the upstream's token ends. The mirror logs in again and copies the rest.
