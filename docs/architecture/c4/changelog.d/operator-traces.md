## 2026-12-31: Operator trace export

The API and durable create workers can send spans to an operator-configured OTLP/HTTP backend. A replica-local provider and bounded batch queue keep the collector out of the request path. Trace context stays within the process, and only allowlisted attributes leave it.
