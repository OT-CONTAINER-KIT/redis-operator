# Development guidelines

## Code style

- Make code self-explanatory through clear names and straightforward control
  flow. Use comments only to explain intent or constraints that are hard to
  infer from the code itself.

## Code placement

- Put Redis and Sentinel commands, response parsing, and protocol error handling
  in `internal/service/redis`. Keep this package independent of Kubernetes
  clients and resource types.
- Keep workload-specific desired state, reconciliation order, and recovery
  decisions in the controller that owns the workflow.
- Use `internal/controller/common/redis` when multiple controllers need the
  same operation involving both Kubernetes and Redis. Keep controller-specific
  policy in its controller. Skip wrappers that only forward a call.

## Shared packages

- Extract a shared package when callers need the same behavior and error
  handling. Using the same Kubernetes Kind alone does not justify sharing
  a reconciler.
- A shared resource reconciler updates only the fields it manages, preserves
  server defaults and unrelated fields, and skips writes when the managed
  fields already match.
- When a caller needs an interface, define it where it is used and include
  only the methods the caller needs.

## Legacy code

- Before adding Redis logic, check `internal/k8sutils` and the intended
  package for an existing implementation.
- When a change touches legacy logic and moving it keeps the PR focused,
  migrate that logic to the appropriate package. Update the affected callers
  and remove the old implementation once it has no callers.
