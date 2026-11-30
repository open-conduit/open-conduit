// A toolbelt forward CA for tests, as extension.ForwardAuthority is the
// host's: an ECDSA P-256 CA that lives only in memory, signing a server
// certificate for the forward's IP and ForwardServerName and a client
// certificate naming one execution. Node can verify certificates but not
// make them, so this writes the few X.509 structures it needs in DER
// itself. It is for the test host's forward check, never for a host.

import {
  type KeyObject,
  generateKeyPairSync,
  randomBytes,
  sign,
} from "node:crypto";
import { isIPv4 } from "node:net";
import {
  ForwardCAFile,
  ForwardCertFile,
  ForwardServerName,
} from "./forward.ts";

function len(n: number): Buffer {
  if (n < 0x80) return Buffer.from([n]);
  const bytes: number[] = [];
  for (let v = n; v > 0; v >>= 8) bytes.unshift(v & 0xff);
  return Buffer.from([0x80 | bytes.length, ...bytes]);
}

function tlv(tag: number, ...content: Buffer[]): Buffer {
  const body = Buffer.concat(content);
  return Buffer.concat([Buffer.from([tag]), len(body.length), body]);
}

const seq = (...c: Buffer[]) => tlv(0x30, ...c);
const set = (...c: Buffer[]) => tlv(0x31, ...c);
const explicit = (n: number, ...c: Buffer[]) => tlv(0xa0 | n, ...c);

function integer(b: Buffer): Buffer {
  let i = 0;
  while (i < b.length - 1 && b[i] === 0) i++;
  const v = b.subarray(i);
  return tlv(0x02, v[0]! & 0x80 ? Buffer.concat([Buffer.from([0]), v]) : v);
}

function oid(dotted: string): Buffer {
  const [a, b, ...rest] = dotted.split(".").map(Number) as number[];
  const out = [a! * 40 + b!];
  for (const n of rest) {
    const groups: number[] = [];
    for (let v = n; ; v = Math.floor(v / 128)) {
      groups.unshift(v % 128);
      if (v < 128) break;
    }
    out.push(...groups.map((g, i) => (i < groups.length - 1 ? g | 0x80 : g)));
  }
  return tlv(0x06, Buffer.from(out));
}

function time(d: Date): Buffer {
  const iso = d.toISOString().replace(/[-:T]/g, "").slice(0, 14) + "Z";
  // UTCTime until 2050, GeneralizedTime after, as RFC 5280 says.
  return d.getUTCFullYear() < 2050
    ? tlv(0x17, Buffer.from(iso.slice(2)))
    : tlv(0x18, Buffer.from(iso));
}

function name(cn: string): Buffer {
  return seq(set(seq(oid("2.5.4.3"), tlv(0x0c, Buffer.from(cn)))));
}

function extension(id: string, critical: boolean, value: Buffer): Buffer {
  return seq(
    oid(id),
    ...(critical ? [tlv(0x01, Buffer.from([0xff]))] : []),
    tlv(0x04, value),
  );
}

function ipBytes(ip: string): Buffer {
  if (isIPv4(ip)) return Buffer.from(ip.split(".").map(Number));
  const [head, tail] = ip.split("::") as [string, string?];
  const left = head ? head.split(":") : [];
  const right = tail ? tail.split(":") : [];
  const groups =
    tail === undefined
      ? left
      : [
          ...left,
          ...Array<string>(8 - left.length - right.length).fill("0"),
          ...right,
        ];
  return Buffer.concat(
    groups.map((g) => {
      const b = Buffer.alloc(2);
      b.writeUInt16BE(parseInt(g, 16));
      return b;
    }),
  );
}

const ecdsaWithSHA256 = seq(oid("1.2.840.10045.4.3.2"));
const validity = 10 * 365 * 24 * 3600 * 1000;

function pem(type: string, der: Buffer): string {
  const b64 = der.toString("base64").replace(/(.{64})/g, "$1\n");
  return `-----BEGIN ${type}-----\n${b64.trimEnd()}\n-----END ${type}-----\n`;
}

interface Signed {
  cert: string;
  key: string;
}

/** The host's CA for one test's forwards (extension.ForwardAuthority). */
export class ForwardAuthority {
  readonly #key: KeyObject;
  /** The CA's PEM certificate. */
  readonly certificate: string;

  constructor() {
    const { privateKey, publicKey } = generateKeyPairSync("ec", {
      namedCurve: "prime256v1",
    });
    this.#key = privateKey;
    this.certificate = this.#sign(
      "Open Conduit toolbelt forward CA",
      publicKey,
      [
        // basicConstraints: a CA, signing no other CA.
        extension(
          "2.5.29.19",
          true,
          seq(tlv(0x01, Buffer.from([0xff])), tlv(0x02, Buffer.from([0]))),
        ),
        // keyUsage: keyCertSign.
        extension("2.5.29.15", true, tlv(0x03, Buffer.from([0x02, 0x04]))),
      ],
    );
  }

  #sign(cn: string, key: KeyObject, extensions: Buffer[]): string {
    const now = Date.now();
    const tbs = seq(
      explicit(0, tlv(0x02, Buffer.from([2]))),
      integer(Buffer.concat([Buffer.from([0x01]), randomBytes(15)])),
      ecdsaWithSHA256,
      name("Open Conduit toolbelt forward CA"),
      seq(time(new Date(now - 3600_000)), time(new Date(now + validity))),
      name(cn),
      key.export({ type: "spki", format: "der" }),
      explicit(3, seq(...extensions)),
    );
    const signature = sign("sha256", tbs, this.#key);
    return pem(
      "CERTIFICATE",
      seq(tbs, ecdsaWithSHA256, tlv(0x03, Buffer.from([0]), signature)),
    );
  }

  #leaf(cn: string, server: boolean, ip?: string): Signed {
    const { privateKey, publicKey } = generateKeyPairSync("ec", {
      namedCurve: "prime256v1",
    });
    const sans = server
      ? [
          tlv(0x82, Buffer.from(ForwardServerName)),
          ...(ip ? [tlv(0x87, ipBytes(ip))] : []),
        ]
      : [];
    const cert = this.#sign(cn, publicKey, [
      // keyUsage: digitalSignature.
      extension("2.5.29.15", true, tlv(0x03, Buffer.from([0x07, 0x80]))),
      // extKeyUsage: serverAuth or clientAuth.
      extension(
        "2.5.29.37",
        false,
        seq(oid(server ? "1.3.6.1.5.5.7.3.1" : "1.3.6.1.5.5.7.3.2")),
      ),
      ...(sans.length > 0 ? [extension("2.5.29.17", false, seq(...sans))] : []),
    ]);
    return {
      cert,
      key: privateKey.export({ type: "sec1", format: "pem" }).toString(),
    };
  }

  /**
   * One execution's forward (extension.ForwardAuthority.Credentials): the
   * host's server certificate for ip and ForwardServerName, and the run's
   * files, by name, to write beside the port file.
   */
  credentials(
    execution: string,
    ip: string,
  ): { server: Signed; files: Record<string, string> } {
    const client = this.#leaf(execution, false);
    return {
      server: this.#leaf(ForwardServerName, true, ip),
      files: {
        [ForwardCAFile]: this.certificate,
        [ForwardCertFile]: client.cert + client.key,
      },
    };
  }
}
