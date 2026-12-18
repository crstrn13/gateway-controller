# Observability conventions

Conventions for the signals this controller emits — metrics, logs, and status
conditions — so they stay consistent as the code grows. For the signals
available today and how to read them, see [observability.md](observability.md).

## Signal rule

Every control-plane failure needs at least one useful signal: a **condition** to
explain the state of an individual resource (the user's signal), a **metric** to
measure scope and frequency (the operator's signal), and a **log** to diagnose a
specific attempt (the engineer's signal). Conditions and metrics are not
interchangeable — a per-object condition does not tell an operator how often a
failure happens across the fleet.

## Logging

- Use `log.V(1).Info("reconciling {resource}")` at the start. The reconcile
  logger from the context already carries the resource name and namespace; add
  resource identifiers only when logging outside that context.
- Use `log.Error(err, "...")` only for actual failures.
- The framework logs returned errors. Wrap them with the failing operation, for
  example `fmt.Errorf("reconcile configmap: %w", err)`.
- Add a separate log only when it conveys new information, such as a transition
  from failure to recovery, and log the transition once.
- Never put Secret values or raw rendered configuration into any log, message, or
  error.

## Metrics

- Register custom metrics on controller-runtime's metrics Registry so the manager
  endpoint serves them alongside the built-ins (see
  [metrics.go](../pkg/controller/praxis/metrics.go)).
- Use the `gateway_controller_` prefix. Counters end in `_total` and count events
  or attempts; gauges report current values; use histograms and the `_seconds`
  suffix for durations.
- Define a fixed, bounded set of values for each label. Keep resource names,
  namespaces, UIDs, condition messages, and error text out of labels; put
  per-object detail in conditions and logs.
- Use a custom outcome metric when operators need to measure a failure reported in
  status that returns no error: the built-in reconcile counter reports `success`
  when there is no error or requeue, and `requeue_after` for a scheduled retry.
  See `gateway_controller_reconcile_outcomes_total`.
- Document in the metric's `Help` text when a gauge reflects manager process
  state: after a restart it can undercount while reconciles rebuild that state.
  Test how the gauge converges after startup, recovery, and deletion.

## Status conditions

- Use `apimeta.SetStatusCondition` with a `metav1.Condition` literal; leave
  `LastTransitionTime` unset.
- Use a stable `reason` for automation, from the condition type and reason
  constants in the resource's API package (or package-level reason constants
  where the API package declares none). Keep the
  [status reference](status-reference.md) aligned with the reasons the controller
  writes.
- Include a human-readable `message` that names the failed operation or the
  blocking dependency. Bound messages that include error or spec text (see
  `truncateToRuneBoundary` in the praxis layer).
- Set `observedGeneration` to the generation the condition evaluated, normally
  `resource.Generation`; preserve it when retaining a condition from an earlier
  attempt.
- Include the dependency's reason in the message when its condition describes its
  current generation, keeping the parent condition's reason stable.
- Keep publication and readiness claims distinct: a failed attempt and the last
  successful publication can both be relevant, so record each without losing the
  identity of the last successfully published revision.
