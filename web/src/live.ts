import { authHeaders } from "./api";
import type { Invalidation } from "./snapshots";

// fetch keeps Telegram credentials in headers: native EventSource cannot set them.
export function startLiveUpdates(
  signal: (force: boolean, change?: Invalidation) => Promise<boolean>,
  needsRefresh?: () => boolean,
) {
  let stopped = false;
  let connected = false;
  let stateHealthy = false;
  const read = async (force = false, change?: Invalidation) => {
    stateHealthy = await signal(force, change);
  };
  let controller: AbortController | undefined;
  let retry: ReturnType<typeof setTimeout> | undefined;
  let update: ReturnType<typeof setTimeout> | undefined;
  let delay = 1000;
  let pending: Invalidation | undefined;
  const tg = window.Telegram?.WebApp;
  const visible = () =>
    document.visibilityState !== "hidden" && tg?.isActive !== false;
  const flush = () => {
    update = undefined;
    if (stopped || !visible()) return;
    const change = pending;
    pending = undefined;
    // Without a parsed signal the change is unknown and must refetch.
    void read(change?.force ?? true, change);
  };
  const invalidate = (change?: Invalidation) => {
    // A revision pins the minimum acceptable snapshot; force marks an unknown
    // change. Bursts merge so the strongest pending signal survives.
    pending = change
      ? {
          force: !!pending?.force || !!change.force,
          revision: change.revision ?? pending?.revision,
          domain: !pending || pending.domain === change.domain ? change.domain : undefined,
        }
      : { force: true, revision: pending?.revision };
    if (stopped || !visible() || update) return;
    // Coalesce bursts; request a trailing read if a snapshot is in flight.
    update = setTimeout(flush, 50);
  };
  const parseSignal = (payload: string | undefined): Invalidation => {
    if (payload) {
      try {
        const parsed = JSON.parse(payload) as {
          revision?: unknown;
          force?: unknown;
          domain?: unknown;
        };
        if (parsed && typeof parsed === "object") {
          const revision =
            typeof parsed.revision === "string" ? parsed.revision : undefined;
          const force = parsed.force === true;
          // A bare frame without a revision or force flag reports an unknown
          // change that only a forced refetch can resolve.
          return revision || force
                      ? { revision, force, domain: parsed.domain === "queue" || parsed.domain === "grades" ? parsed.domain : undefined }
                      : { force: true };
        }
      } catch {
        // Not JSON: treat as an unknown change below.
      }
    }
    return { force: true };
  };
  async function connect() {
    if (stopped || !visible()) return;
    const attempt = new AbortController();
    controller = attempt;
    let watchdog: ReturnType<typeof setTimeout>;
    const alive = () => {
      clearTimeout(watchdog);
      watchdog = setTimeout(() => attempt.abort(), 45000);
    };
    alive();
    try {
      const response = await fetch("/api/updates", {
        headers: { ...authHeaders(), Accept: "text/event-stream" },
        signal: attempt.signal,
        cache: "no-store",
      });
      if (
        !response.ok ||
        !response.headers.get("content-type")?.includes("text/event-stream") ||
        !response.body
      )
        throw new Error("Stream unavailable");
      const reader = response.body.getReader();
      const decoder = new TextDecoder();
      let buffer = "";
      try {
        while (!attempt.signal.aborted) {
          const { value, done } = await reader.read();
          if (done) break;
          alive();
          buffer += decoder.decode(value, { stream: true });
          // Keep partial frames/chunks, including split CRLF sequences.
          let boundary: RegExpExecArray | null;
          while ((boundary = /\r?\n\r?\n/.exec(buffer))) {
            const frame = buffer.slice(0, boundary.index);
            buffer = buffer.slice(boundary.index + boundary[0].length);
            if (stopped || controller !== attempt || attempt.signal.aborted)
              return;
            const lines = frame.split(/\r?\n/);
            const event = lines
              .find((line) => line.startsWith("event:"))
              ?.slice(6)
              .trim();
            if (event === "change") {
              connected = true;
              delay = 1000;
              // The initial/reconnected stream reports the current revision, so
              // an already fresh snapshot skips the refetch entirely.
              invalidate(
                parseSignal(
                  lines.find((line) => line.startsWith("data:"))?.slice(5).trim(),
                ),
              );
            } else if (event === "unavailable") {
              connected = false;
            }
          }
          if (buffer.length > 65536) throw new Error("Invalid stream frame");
        }
      } finally {
        reader.releaseLock();
      }
    } catch {
      // Polling remains available while the stream reconnects.
    } finally {
      clearTimeout(watchdog!);
      attempt.abort();
      if (controller === attempt) {
        connected = false;
        controller = undefined;
        if (!stopped && visible()) {
          retry = setTimeout(connect, delay);
          delay = Math.min(delay * 2, 15000);
        }
      }
    }
  }
  const resume = () => {
    clearTimeout(retry);
    const previous = controller;
    controller = undefined;
    previous?.abort();
    connected = false;
    if (!stopped && visible()) {
      delay = 1000;
      invalidate();
      void connect();
    }
  };
  const fallback = setInterval(() => {
    if ((!connected || (needsRefresh?.() ?? !stateHealthy)) && visible())
      void read(false);
  }, 3000);
  document.addEventListener("visibilitychange", resume);
  window.addEventListener("online", resume);
  tg?.onEvent?.("activated", resume);
  tg?.onEvent?.("deactivated", resume);
  void connect();
  return () => {
    stopped = true;
    clearInterval(fallback);
    clearTimeout(retry);
    clearTimeout(update);
    controller?.abort();
    document.removeEventListener("visibilitychange", resume);
    window.removeEventListener("online", resume);
    tg?.offEvent?.("activated", resume);
    tg?.offEvent?.("deactivated", resume);
  };
}
