// The package's fixture modes, which only the integration tests start
// (integration TestTSJWKSVerifier): the negative controls.
//
//   jwks-extension lax|trusting
//
// lax accepts a token outside its validity window, trusting one no issuer
// key signed; each must fail the shared verifier cases.

import { build } from "./verifier.ts";

/**
 * The certification fixture (verifiers.policy): an issuer config with an
 * Ed25519 key generated for it and its private key discarded, so no token
 * can be signed by it, two configs validate must refuse, and tokens
 * credential.verify must refuse under the accepted one.
 */
const certification = {
  fixture: {
    verifiers: [
      {
        type: "jwks",
        config: {
          issuer: "https://login.example.com/",
          audience: "open-conduit",
          keys: {
            keys: [
              {
                kty: "OKP",
                crv: "Ed25519",
                x: "zc8eW7Cc12cevqpQkA7wqwEQRFSOcIGHnLvixDF3rp0",
                kid: "example",
              },
            ],
          },
        },
        refused_tokens: [
          // alg none, unsigned.
          "eyJhbGciOiJub25lIn0.eyJpc3MiOiJodHRwczovL2xvZ2luLmV4YW1wbGUuY29tLyIsImF1ZCI6Im9wZW4tY29uZHVpdCIsInN1YiI6ImFsaWNlIiwiZXhwIjo0MTAyNDQ0ODAwfQ.",
          // HS256, a shared-secret signature.
          "eyJhbGciOiJIUzI1NiIsImtpZCI6ImV4YW1wbGUifQ.eyJpc3MiOiJodHRwczovL2xvZ2luLmV4YW1wbGUuY29tLyIsImF1ZCI6Im9wZW4tY29uZHVpdCIsInN1YiI6ImFsaWNlIiwiZXhwIjo0MTAyNDQ0ODAwfQ.c2lnbmF0dXJl",
          // EdDSA under the fixture's key ID, signed by another key.
          "eyJhbGciOiJFZERTQSIsImtpZCI6ImV4YW1wbGUifQ.eyJpc3MiOiJodHRwczovL2xvZ2luLmV4YW1wbGUuY29tLyIsImF1ZCI6Im9wZW4tY29uZHVpdCIsInN1YiI6ImFsaWNlIiwiZXhwIjo0MTAyNDQ0ODAwfQ.9Apap9JrBfRO1vYSmoAa4cRpy4CAd-zFWZmyPHSWo7jdgJ4GMPGIThP2AOjxFO3wpA0xOuydNXGDFJmEEEa4AQ",
        ],
      },
      {
        type: "jwks",
        config: {
          issuer: "http://login.example.com/",
          audience: "open-conduit",
          jwks_url: "https://login.example.com/keys",
        },
        refused: true,
      },
      {
        type: "jwks",
        config: {
          issuer: "https://login.example.com/",
          audience: "open-conduit",
        },
        refused: true,
      },
    ],
  },
};

/** The extension mode args name, or undefined for an unknown mode. */
export function fixture(args: string[]) {
  const [mode] = args;
  const command = ["jwks-extension", ...args];
  switch (mode) {
    case undefined:
      return build().certification(certification);
    case "lax":
      return build({ lax: true, command });
    case "trusting":
      return build({ trusting: true, command });
  }
  return undefined;
}
