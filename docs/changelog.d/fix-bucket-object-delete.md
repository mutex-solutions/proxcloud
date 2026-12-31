### Fixed

- Deleting an object in the console or through the API deletes that object only. Before, every object whose name
  began with the same text was deleted with it. Deleting a folder deletes what is in the folder and nothing else.
- A delete without an object name is refused with 400. Before, it emptied the bucket. The other object actions and
  uploads without a name are refused as well.
- Uploads to and downloads from a bucket are no longer cut after 90 seconds. An upload ends only when its sender
  sends nothing for two minutes. If your own ingress ends requests after a minute, raise its read timeout as well.
