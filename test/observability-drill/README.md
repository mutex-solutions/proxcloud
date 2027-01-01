# The monitoring drill

Proves [docs/monitoring.md](../../docs/monitoring.md) on a real test installation: that the metrics, alerts, traces and
project metrics say what is true, show nobody too much, and change no charge. **Never run it on a site with customers.**
It blocks a provider, restarts the API and, if you let it, goes back to an earlier build for a moment.

```sh
bash test/observability-drill/run.sh --list              # the points
bash test/observability-drill/run.sh                     # all of them, about five hours
bash test/observability-drill/run.sh --only private-listener,facts,revocation
```

Each point prints `PASS`, `FAIL` or `SKIP` with the reason. The exit code is `1` after a `FAIL`, or when something could
not be taken back: a line `LEFT` then names what to do by hand, also for a create whose answer never came and that the drill
did not find again by its name. A point that lacks a setting is skipped and names it. `SKIP`
is not a proof.

It needs bash, Docker and python3 (3.9 or newer) on a Linux machine that reaches both API replicas. There it starts
Prometheus with the shipped scrape job and alerts, and an OpenTelemetry Collector that writes to a file. At the end, also
after a failure or Ctrl-C, it removes both, its folder with the copy of the metrics token, and what it made in the portal.
The project of `suspension` counts as removed when nothing of it is left in the database, which takes up to half an hour. Let
the drill end by itself, and keep the sessions in the token files fresh until then.

## The test installation

- Two API replicas on one primary database, both with the scheduled jobs on, the metrics listener, project metrics and, for
  `traces`, an OTLP endpoint that is the address of this machine, without sampling.
- One Proxmox provider and two projects of two different customers, both with access to it. For `customer-scrape`, make a
  database, Kubernetes cluster and load balancer in project A. The drill creates its own test server to measure there.
  For `billing`, keep a separate server running in project A. Neither project may have functions, runners or a Vault then:
  their bills get new rows by themselves.

## Settings

Every token is read from a file that only you can read, and read again for each request. A customer's session and an
operator's session end after some minutes: let something write a fresh one into the file while the drill runs. Project
tokens do not work here, because only a signed-in person can make one.

| Variable | Needed for | What it is |
|---|---|---|
| `DRILL_API_1`, `DRILL_API_2` | all | The application address of each replica itself, such as `http://192.0.2.11:8080` |
| `DRILL_METRICS_1`, `DRILL_METRICS_2` | all | The private listener of each, such as `https://192.0.2.11:9464` |
| `DRILL_METRICS_TOKEN_FILE` | all | The bearer of the listener |
| `DRILL_OPERATOR_TOKEN_FILE` | all | A session of an operator who may change and delete projects |
| `DRILL_CUSTOMER_A_TOKEN_FILE`, `DRILL_CUSTOMER_B_TOKEN_FILE` | all | Sessions of an owner of project A and of an owner of project B. Neither may see the project of the other. |
| `DRILL_PROJECT_A`, `DRILL_PROJECT_B` | all | The IDs of the two projects |
| `DRILL_CA_FILE` | HTTPS with a private CA | The CA of the addresses above. Without it only public CAs are trusted. |
| `DRILL_METRICS_SERVER_NAME` | as in `scrape.yaml` | The name that Prometheus checks in both certificates. The drill itself asks by address, so they need that one too. |
| `DRILL_MANAGEMENT_1` | optional | The management address of the first replica, to see that it does not serve the metrics |
| `DRILL_COLLECTOR_ADDRESS` | `traces` | Where the collector listens, such as `192.0.2.10:4318`. Default `127.0.0.1:4318`. |
| `DRILL_PROMETHEUS_PORT` | optional | Port of Prometheus on `127.0.0.1`. Default `19090`. |
| `DRILL_SERVER_FILE` | `traces`, `customer-scrape`, `suspension` | JSON body of a server create in project A, without a name: `{"data": {...}}`. Use an image of the provider, not one of project A: `suspension` builds the same server in its own project, with a network that it makes there. |
| `DRILL_SERVICE_ID`, `DRILL_REGION` | optional | The provider and region of that server when there are several |
| `DRILL_ORGANIZATION` | `suspension` | The organization of customer A, where the drill makes a project with a server and deletes both |
| `DRILL_QUIET_MINUTES` | optional | How long all alerts must be quiet before `alerts` blocks the provider. Default `60`. |

What only the owner of the lab can do is a command that `bash -c` runs. It has to come back with `0` when the change is
made. Its output is never shown.

| Variable | Needed for | What it does |
|---|---|---|
| `DRILL_SQL` | `facts`, `suspension`, `billing`, `default-off` | Reads SQL from its input and prints the rows with tabs, for example `psql -X -q -A -t -F "$(printf '\t')" "$DSN"` |
| `DRILL_LOAD` | `customer-scrape` | Loads the CPUs of the server whose ID and name are `$1` and `$2` for about five minutes, in the background |
| `DRILL_LOCK_SAMPLES` | `billing` | Locks the table `server_use` and keeps the lock for two hours, in a session with the application name `$1`, for example `psql "$DSN" -c "SET application_name='$1'; BEGIN; LOCK TABLE server_use IN ACCESS EXCLUSIVE MODE; SELECT pg_sleep(7200)"`. The drill ends the session of that name and no other. Use the database and role of `DRILL_SQL`. |
| `DRILL_BLOCK_PROVIDER`, `DRILL_UNBLOCK_PROVIDER` | `alerts` | Block and free the way from both replicas to Proxmox |
| `DRILL_SWITCH_OFF`, `DRILL_SWITCH_ON` | `default-off` | Remove the settings of the metrics, traces and project metrics from both replicas and restart them; set them again |
| `DRILL_OLD_VERSION`, `DRILL_NEW_VERSION` | `back-and-forth` | Start an earlier v0.20 build without these features on both replicas; go back to this one |

## What takes long

`billing` waits for a full hour, measures one hour and then another with the lock, so it takes up to four hours. Change no
resource of the two projects meanwhile, and do not start it on the last day of a month. That time counts as the quiet time of
`alerts`, which comes after it and takes about half an hour more. `private-listener` also prints the samples, size and time of an
operator scrape: below 20,000 samples, 3 MB and one second.

`python3 -m unittest discover -s test/observability-drill` tests the script without a lab: each point has to pass on a good
one that the test plays, and to notice its own fault.
