# Trae protocol references

The `auth` and `upstream` packages are adapted from
[mmqz/cpa-multi-plugins](https://github.com/mmqz/cpa-multi-plugins), commit
`2f8193a961d80eb1ea51ad8b5e6a5d8669947acc`, copyright 2026 mmqz,
under the MIT license reproduced in `LICENSE`.

That project identifies Sliverkiss/traework2api as the source of its domestic
SOLO protocol. This notice records the implementation provenance; protocol
behavior was also compared with connectedGraph/trae2api-web and buddy-proxy.
Gateway orchestration, authorization and management remain work2api code.

Desktop storage decoding and the domestic OAuth handoff sentinel follow buddy-proxy, commit 4858cb8c22213ee17e2256b1d91d6ce67f646cdd, copyright (c) 2026 Mayer (MIT; license also reproduced in LICENSE).

The v5 bridge follows [magpie-community/plugins](https://github.com/magpie-community/plugins/tree/d32384318baa88d2f2a48f31a64870438a0a1133/packages/trae)
(MIT, see LICENSE). The tool prompt and rejected-call recovery are adapted via that
bridge from [Trae-mouth](https://github.com/taylorpelisse/Trae-mouth), `app/upstream/native_v5.py`,
under the [Apache License 2.0](Apache-2.0.txt). The Go port uses the client's
tool names, deterministic examples and the gateway's shared dispatch limit.
