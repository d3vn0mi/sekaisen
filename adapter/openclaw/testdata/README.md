# Test data for the OpenClaw adapter

## protocol.schema.json

The OpenClaw gateway's published protocol contract, vendored unchanged from the npm package
`@openclaw/gateway-protocol` at version **2026.9.2**, the version that matches the gateway this
adapter targets (OpenClaw 2026.9.2, wire protocol 4).

- Fetched with `npm pack @openclaw/gateway-protocol@2026.9.2`; the tarball matched the registry's
  `dist.integrity` (`sha512-zq4rFrTnmzjIHD2Pq/cxUqT3nzYjYxXizRKO7IqtHwnHQP0MaJA+Uthlt4f5Y/FLatAqpoI81SzN7mfQ0sifWQ==`).
- SHA-256 of `protocol.schema.json`: `b7bb8b895b576d00be8108659a31fd5556fb02a3e3ba62baaacabe30dc04f862`
  (checked by `TestVendoredSchemaUnchanged`).
- Licence: MIT, Copyright (c) 2026 OpenClaw Foundation. The full notice is in
  [`LICENSE.openclaw-gateway-protocol`](LICENSE.openclaw-gateway-protocol), copied from the package.

Never edit it. To move to another gateway version, replace the file with that version's, update the
version and both hashes here and in the test, and run the tests: a frame the client or the fake
gateway builds that the new contract refuses fails them.

The tests validate every frame both ways against this contract. A definition is validated by this
repository's own JSON Schema validator wherever it compiles whole. The validator implements a
documented subset of JSON Schema, and a few parts of the contract use keywords outside it
(`patternProperties`, `uniqueItems`, the annotation `x-openclaw-since`); the contract is never
rewritten to fit. Above those parts the tests walk the schema themselves (type, required names, no
unknown names where `additionalProperties` is false, array items) and compile each property whole
again; the parts themselves are checked by hand. `protocol_test.go` lists both sets by JSON pointer
and `TestProtocolLeaves` pins them.

## device-auth-v3.json

A device-auth signing vector: a fixed test key (the seed is the bytes 0 to 31), the fields of a
connect, the v3 payload and its Ed25519 signature, as OpenClaw 2026.9.2's own
`buildDeviceAuthPayloadV3` and signing code produce them. The token in it is a test string, not a
credential. `TestSignPayloadVector` checks that this adapter builds the same payload and signature.

## Author

d3vn0mi
