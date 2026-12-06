# ACP v2 qualification fixtures

`schema-v2.json` is the unmodified upstream `schema/v2/schema.json` at
`69b215b69a45d4fad91a767aefe0cd3cbda7b8bb` from
https://github.com/agentclientprotocol/agent-client-protocol . Its Apache-2.0
license is `schema-LICENSE`; the client pins and tests its SHA-256.

`q02-completion.jsonl` is an iterion-authored adversarial wire sequence. Every
`update` is validated offline against that schema. Non-wire `op`, `candidate`
and `text` fields are fixture assertions. Q01/Q03/Q11 and the process/permission
interleavings use executable fixtures in the Go tests, because a static sequence
cannot prove concurrency or disconnection semantics.
