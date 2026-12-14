# KServe and llm-d E2E on Vind

This standalone Go test module exercises llm-d endpoint picking through a real
Praxis deployment. KServe v0.20.0 reconciles one `LLMInferenceService` into
two CPU vLLM replicas, an endpoint picker (EPP), and an `InferencePool`. Setup
checks their controller owner references before testing traffic. Praxis calls
EPP directly and sends inference requests to its selected worker; no second
gateway or Gateway API route is used.

The existing gateway E2E suite and CI do not run it.
Praxis e2e-framework owns Vind setup and teardown, fixture setup, and the
named assessments. Gomega assertions use the current `testing.T`; there is
no Ginkgo runner or `kubectl` invocation.

## Run locally

Use a Linux host running Docker locally with the containerd image store and
the `br_netfilter` kernel module loaded. You also need Go, Helm, vcluster CLI 0.38.0,
and two local images. KServe and its prerequisites are installed into the
disposable test cluster. From the repository root:

```sh
make docker-build IMG=gateway-controller:dev
docker build --file Containerfile --tag praxis-ai:llmd-e2e \
  --build-arg PRAXIS_AI_FEATURES=full,llmd-ext-proc \
  https://github.com/praxis-proxy/ai.git#b1115f0d2f1b1284aed7de562e2e45ed1b6887f5
cd test/llmd
go test -count=1 -v -timeout=40m ./...
```

Set `LLMD_PRAXIS_IMAGE` to use a different local Praxis AI image built with
`llmd-ext-proc` and the `praxis` binary alias. By default, the suite looks for
`vcluster` on PATH; set `VCLUSTER_BIN` to use a specific binary.

The framework installs the shared fixture once per test binary, even when
you select a single assessment with Go's subtest filter:

```sh
go test -count=1 -v -run '^TestLLMDRouting$/^endpoint-picker$/^flow-control$'
```

## Real CPU vLLM: prefix-cache affinity

From this module, run:

```sh
go test -count=1 -v -timeout=40m .
```

Every run deploys real vLLM workers and runs the prefix-cache assessment.
The worker spec, request-ID logger, and picker profile are adapted from
[Praxis AI's real-EPP fixture](https://github.com/praxis-proxy/ai/tree/e915e99d9ab315f83635f103afe115e2f504229b/tests/environment/real_epp).
Allow for two CPU workers requesting 5 GiB RAM each, an AVX2-capable x86 host,
and downloads of the CPU image and pinned Qwen3-0.6B model.

Fresh prompts warm distinct prefixes on both workers. The test checks EPP's
selected endpoint against the request ID in that worker's ingress log, and reads
vLLM's cached-token count from the completion response. Fresh prefixes must have
no hits; repeated prefixes must reach the warmed worker and reuse tokens.

## Additional assessments on the same real workers

- **Empty pool:** Scale down through `LLMInferenceService` and probe during
  the rollout. Require HTTP 503 once EPP sees no
  workers, then verify requests succeed after restoring the workers. The
  transition probe fails if the gateway does not respond within 15 seconds.
  The pinned Praxis image reproduced this timeout with both the original
  direct fixtures and the KServe-backed setup on Vind. In both runs, the
  settled empty-pool and recovery checks passed.
- **Workers NotReady:** Fail both readiness probes without replacing the worker
  pods. Require HTTP 503 once EPP removes them, then verify recovery.
- **EPP unavailable:** With healthy workers but no EPP pods, Praxis returns
  HTTP 503 without forwarding the request. KServe preserves changes made
  through the scale subresource because scheduler replicas are
  left unspecified. Verify recovery after restoring the replicas.
- **Flow control:** With a test-only EPP queue budget smaller than one request,
  Praxis returns HTTP 429 and EPP logs a capacity rejection for that request.
- **Queue expiry:** Keep both workers busy and require HTTP 429 with EPP's
  queue-expiry reason for a third request.
- **Trusted routing headers:** Check both a normal chat request and one with
  invalid, conflicting client routing headers. In both cases, real EPP must
  report the model from the request body, and its selected vLLM worker must log
  receipt of the same request ID.

LoRA and MaaS publication are outside this suite's scope.
