### Fixed

- **Object storage**. When the store does not answer a read, the S3 gateway now also asks a second time for the AWS SDKs. They send `?x-id=GetObject` with every object they read, and the rule of 0.18.1 did not know it, so such a read waited for 60 seconds and failed. Services gateway chart 0.5.1.
