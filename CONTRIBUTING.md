# Contributing

Please open an issue describing the deployment constraint or failure before proposing a large redesign. Small fixes should include a regression test and an explanation of lifecycle/security implications.

```sh
go test -count=1 ./...
go vet ./...
go test -race ./...
```

Android/arm64 lacks race support; use a supported Linux/macOS toolchain or CI. Do not interpret a configured CI workflow as a verified passing run.

Keep `protocol` as the shared wire definition. Preserve client-owned target authorization and the distinction between control reconnect, data reconnect, config update, drain and immediate cancellation. Do not promise connection migration or arbitrary TCP semantics without tests.

Do not commit credentials, real server configurations, SSH details, private hostnames, local paths from investigations or generated binaries. Use reserved example domains and documentation-only secrets.

Only contribute code you have rights to license under MIT. Attribution alone does not authorize incorporating code from an unlicensed repository. Contributions submitted for inclusion are provided under this project's MIT license.
