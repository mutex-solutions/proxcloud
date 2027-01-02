### Fixed

- From cluster chart 0.3.7, the storage controller on the services cluster and the cluster autoscaler use the renewed client certificate instead of losing API access when the old one expires. Volume operations and scaling can pause briefly during renewal. Already mounted volumes stay available.
