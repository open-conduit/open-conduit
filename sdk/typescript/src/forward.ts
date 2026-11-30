// The toolbelt forward's channel, as extension/forward.go defines it. A
// container provider declared with forward names an address
// (container_provider.forward); the host serves the execution's toolbelt
// there itself, always over mutual TLS under a CA that lives only in its
// memory, and writes the CA's certificate and the execution's client
// certificate and key beside the port file, in the run's directory. A run
// on another machine, or the provider's relay for it, reaches the toolbelt
// with dialForward, which verifies the host and presents the execution's
// certificate, and never falls back to cleartext: a forward that crosses a
// network can't be read or impersonated on the way.

import { readFile } from "node:fs/promises";
import { isIP, isIPv4 } from "node:net";
import { dirname, join } from "node:path";
import { type TLSSocket, connect } from "node:tls";

/** The file, beside the toolbelt socket, holding the port the host serves the forward on. */
export const ForwardPortFile = "toolbelt.port";
/** Beside it, the address the host serves the forward at, which a client told no host dials. */
export const ForwardHostFile = "toolbelt.host";
/** Beside it, the PEM certificate of the CA that signs the forward's certificates. */
export const ForwardCAFile = "toolbelt-ca.pem";
/** Beside it, the execution's PEM client certificate and its key. */
export const ForwardCertFile = "toolbelt-client.pem";
/** The name a client verifies the host's certificate for, whatever address it dials. */
export const ForwardServerName = "toolbelt.open-conduit.invalid";

/**
 * Checks an address a provider's forward names, as the host does
 * (extension.ForwardAddress): a literal loopback or private IP, never a
 * name, or a public or unspecified address. It throws otherwise.
 */
export function forwardAddress(host: string): void {
  // Node's isIP accepts an IPv6 zone ID ("fd00::1%eth0"); Go's
  // net.ParseIP doesn't, so the host refuses one.
  if (
    host.includes("%") ||
    !(isIP(host) && (loopback(host) || privateIP(host)))
  )
    throw new Error(
      `the provider named ${JSON.stringify(host)}, not a loopback or private IP address`,
    );
}

function v4(host: string): number[] | undefined {
  if (isIPv4(host)) return host.split(".").map(Number);
  // An IPv4-mapped IPv6 address is the IPv4 address, as Go reads it.
  const m = /^::ffff:(\d+\.\d+\.\d+\.\d+)$/i.exec(host);
  return m && isIPv4(m[1]!) ? m[1]!.split(".").map(Number) : undefined;
}

function loopback(host: string): boolean {
  const a = v4(host);
  if (a !== undefined) return a[0] === 127;
  return expand(host) === "0000:0000:0000:0000:0000:0000:0000:0001";
}

function privateIP(host: string): boolean {
  const a = v4(host);
  if (a !== undefined)
    return (
      a[0] === 10 ||
      (a[0] === 172 && a[1]! >= 16 && a[1]! < 32) ||
      (a[0] === 192 && a[1] === 168)
    );
  // fc00::/7, the unique local addresses.
  return (parseInt(expand(host).slice(0, 2), 16) & 0xfe) === 0xfc;
}

/** The eight groups of an IPv6 address, each four hex digits. */
function expand(host: string): string {
  const [head, tail] = host.toLowerCase().split("::") as [string, string?];
  const left = head === "" ? [] : head.split(":");
  const right = tail === undefined || tail === "" ? [] : tail.split(":");
  const groups =
    tail === undefined
      ? left
      : [
          ...left,
          ...Array<string>(8 - left.length - right.length).fill("0"),
          ...right,
        ];
  return groups.map((g) => g.padStart(4, "0")).join(":");
}

/**
 * The forward's material as files by name (extension.ForwardMaterial.Files),
 * to write owner-only beside the run's toolbelt path, where dialForward
 * reads them. The token goes in the run's token file instead.
 */
export function forwardFiles(m: {
  host: string;
  port: string;
  ca: string;
  client: string;
}): Record<string, string> {
  return {
    [ForwardHostFile]: `${m.host}\n`,
    [ForwardPortFile]: `${m.port}\n`,
    [ForwardCAFile]: m.ca,
    [ForwardCertFile]: m.client,
  };
}

/** The PEM blocks of a type in text, each with its armour. */
function blocks(pem: string, type: string): string[] {
  const re = new RegExp(
    `-----BEGIN ${type}-----[\\s\\S]*?-----END ${type}-----`,
    "g",
  );
  return pem.match(re) ?? [];
}

/** The TLS options dialForward uses, from the CA and client certificate in dir, for a client that dials the forward itself (extension.ForwardClientConfig). */
export async function forwardClientOptions(dir: string): Promise<{
  ca: string[];
  cert: string;
  key: string;
  servername: string;
  minVersion: "TLSv1.3";
  rejectUnauthorized: true;
}> {
  let caPEM: string;
  try {
    caPEM = await readFile(join(dir, ForwardCAFile), "utf8");
  } catch (err) {
    throw new Error(`no toolbelt forward CA: ${String(err)}`);
  }
  const ca = blocks(caPEM, "CERTIFICATE");
  if (ca.length === 0)
    throw new Error(
      `toolbelt forward CA ${join(dir, ForwardCAFile)} holds no certificate`,
    );
  let pair: string;
  try {
    pair = await readFile(join(dir, ForwardCertFile), "utf8");
  } catch (err) {
    throw new Error(`no toolbelt forward client certificate: ${String(err)}`);
  }
  const cert = blocks(pair, "CERTIFICATE");
  const key = [
    ...blocks(pair, "EC PRIVATE KEY"),
    ...blocks(pair, "PRIVATE KEY"),
  ];
  if (cert.length === 0 || key.length === 0)
    throw new Error(
      "toolbelt forward client certificate holds no certificate and key",
    );
  return {
    ca,
    cert: cert.join("\n"),
    key: key[0]!,
    servername: ForwardServerName,
    minVersion: "TLSv1.3",
    rejectUnauthorized: true,
  };
}

/**
 * Reaches an execution's toolbelt forward as a run does
 * (extension.DialForward): the port in portFile at host, over TLS 1.3,
 * verifying the host's certificate for ForwardServerName against the CA
 * in ForwardCAFile beside it and presenting the client certificate in
 * ForwardCertFile. An empty host is the one in ForwardHostFile beside the
 * port file, so a run dials wherever the forward is served now. It never
 * falls back to cleartext: missing files, a
 * host that doesn't speak TLS or one whose certificate the CA didn't sign
 * reject. The socket it resolves is connected and verified; the host may
 * still refuse the client certificate, which ends the socket.
 */
export async function dialForward(
  portFile: string,
  host: string,
  o: { signal?: AbortSignal; timeoutMs?: number } = {},
): Promise<TLSSocket> {
  let raw: string;
  try {
    raw = await readFile(portFile, "utf8");
  } catch (err) {
    throw new Error(`no toolbelt port: ${String(err)}`);
  }
  const port = Number(raw.trim());
  if (!Number.isInteger(port) || port <= 0 || port > 65535)
    throw new Error(`toolbelt port file ${portFile} names no port`);
  if (host === "") {
    try {
      host = (
        await readFile(join(dirname(portFile), ForwardHostFile), "utf8")
      ).trim();
    } catch (err) {
      throw new Error(`no toolbelt forward host: ${String(err)}`);
    }
    if (host === "") throw new Error("the toolbelt forward host file is empty");
  }
  const tls = await forwardClientOptions(dirname(portFile));
  return new Promise((resolve, reject) => {
    const socket = connect({ host, port, ...tls });
    const timer = setTimeout(
      () => fail(new Error("toolbelt forward: timed out")),
      o.timeoutMs ?? 10_000,
    );
    const abort = () => fail(new Error("toolbelt forward: cancelled"));
    function fail(err: Error) {
      cleanup();
      socket.destroy();
      reject(err);
    }
    function cleanup() {
      clearTimeout(timer);
      o.signal?.removeEventListener("abort", abort);
      socket.off("error", fail);
    }
    if (o.signal?.aborted) return abort();
    o.signal?.addEventListener("abort", abort);
    socket.once("error", fail);
    socket.once("secureConnect", () => {
      cleanup();
      // rejectUnauthorized already refused a host the CA didn't sign; a
      // socket that got here without authorizing is refused all the same.
      if (!socket.authorized) {
        socket.destroy();
        reject(new Error("toolbelt forward: the host is not verified"));
        return;
      }
      resolve(socket);
    });
  });
}
