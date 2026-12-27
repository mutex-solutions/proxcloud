### Fixed

- **S3 object reads** (`proxcloud-services-gateway` 0.4.2). A GET or HEAD of one object could end in a 504 when
  the store left the request unanswered. After 12 seconds without a first byte, the gateway tries once more with
  the usual 60-second timeout. It does not retry writes, lists or multipart operations, or cut short a download.
