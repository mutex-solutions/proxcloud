### Fixed

- **Object storage**. A client that took a burst of a download and then stopped reading could end the S3 gateway: HAProxy 3.2.29 stopped itself, and all connections of that gateway pod were cut. It needs an answer in chunks, which RustFS did not give in our tests. The gateway now runs HAProxy 3.2.31. Services gateway chart 0.5.2.
