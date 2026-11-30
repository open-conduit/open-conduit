// A body the host sends in chunks, one request each, that a package's code
// reads as an AsyncIterable: a backup destination's put and an artifact
// store's import. As io.Pipe does in the Go SDK, each chunk's request is
// answered only once the reader has taken the chunk, so a slow store holds
// the host back rather than the process buffering the whole file.

/** The reader stopped before the body ended (io.ErrClosedPipe). */
export class FeedClosedError extends Error {
  constructor() {
    super("the reader stopped before the body ended");
    this.name = "FeedClosedError";
  }
}

interface Pending {
  chunk: Uint8Array;
  taken: () => void;
  refused: (err: Error) => void;
}

export class Feed implements AsyncIterable<Uint8Array> {
  readonly #queue: Pending[] = [];
  #wake: (() => void) | undefined;
  #ended = false;
  /** Why the body failed (its reader sees it), once it has. */
  #failed: Error | undefined;
  /** The reader stopped (returned, threw or finished): later chunks are refused with this. */
  #stopped: Error | undefined;

  /** Hands the reader chunk, resolving once it has taken it. */
  push(chunk: Uint8Array): Promise<void> {
    if (this.#stopped !== undefined) return Promise.reject(this.#stopped);
    if (this.#ended || this.#failed !== undefined)
      return Promise.reject(new FeedClosedError());
    return new Promise((taken, refused) => {
      this.#queue.push({ chunk, taken, refused });
      this.#signal();
    });
  }

  /** Ends the body: the reader's loop finishes once it has taken everything. */
  end(): void {
    this.#ended = true;
    this.#signal();
  }

  /** Fails the body: the reader's next read throws err. */
  fail(err: Error): void {
    if (this.#failed === undefined) this.#failed = err;
    this.#signal();
  }

  /**
   * The reader has stopped, with the outcome of what read it (a put or an
   * import): chunks still waiting, and any pushed later, are refused with
   * err, or FeedClosedError when it succeeded without reading them.
   */
  stop(err?: unknown): void {
    this.#stopped =
      err instanceof Error
        ? err
        : err === undefined
          ? new FeedClosedError()
          : new Error(String(err));
    for (const p of this.#queue.splice(0)) p.refused(this.#stopped);
  }

  #signal(): void {
    const wake = this.#wake;
    this.#wake = undefined;
    wake?.();
  }

  async *[Symbol.asyncIterator](): AsyncIterator<Uint8Array> {
    try {
      for (;;) {
        if (this.#failed !== undefined) throw this.#failed;
        const next = this.#queue.shift();
        if (next !== undefined) {
          next.taken();
          if (next.chunk.length > 0) yield next.chunk;
          continue;
        }
        if (this.#ended) return;
        await new Promise<void>((resolve) => {
          this.#wake = resolve;
        });
      }
    } finally {
      // A reader that leaves early takes no more.
      if (this.#stopped === undefined && !this.#ended) this.stop();
    }
  }
}
