import { request } from "./api";
import type { State } from "./types";
export type Invalidation = { revision?: string; force?: boolean; domain?: "grades" | "queue" };
const valid = (value?: string): value is string => !!value && /^(0|[1-9]\d*)$/.test(value);
const atLeast = (value?: string, floor?: string) => valid(value) && valid(floor) && BigInt(value) >= BigInt(floor);

export class Snapshots {
  path = "state?view=events";
  healthy = false;
  private epoch = 0;
  private minimum?: string;
  private last?: { path: string; state: State };
  private running?: { path: string; floor?: string; epoch: number; invalidated: boolean; dirty: boolean; promise: Promise<boolean> };
  private waiters = new Map<number, { minimum?: string; accepts: (state: State) => boolean; settle: (ok: boolean) => void }>();
  constructor(private publish: (state: State, path: string) => void, private error: (message: string) => void, private readState = request<State>) {}
  private covers(minimum?: string) {
    return this.healthy && this.last && (this.last.path === this.path || !this.last.state.scope) && (!minimum || atLeast(this.last.state.revision, minimum));
  }
  invalidate = (force = false, signal?: Invalidation): Promise<boolean> => {
    if (valid(signal?.revision)) {
      if (!force && !signal.force && signal.domain && this.covers(this.minimum)) {
        const view = this.last?.state.scope?.view;
        if (view === "group" ||
          (signal.domain === "grades" && view === "events") ||
          (signal.domain === "queue" && (view === "board" || view === "statistics"))) {
          return Promise.resolve(true);
        }
      }
      if (!this.minimum || !atLeast(this.minimum, signal.revision)) this.minimum = signal.revision;
      const forced = force || !!signal.force;
      if (!forced && this.covers(this.minimum)) return Promise.resolve(true);
      return this.refresh(forced);
    }
    return this.refresh(force);
  };
  refresh = (force = false, afterWrite = false, minimum?: string): Promise<boolean> => {
    if (valid(minimum) && (!this.minimum || !atLeast(this.minimum, minimum))) this.minimum = minimum;
    const running = this.running;
    if (running) {
      if (running.path !== this.path || afterWrite && (!valid(minimum) || !atLeast(running.floor, minimum))) {
        running.invalidated = true;
        this.running = undefined;
      } else {
        running.dirty ||= force;
        return running.promise;
      }
    }
    const read = { path: this.path, floor: this.minimum, epoch: this.epoch, invalidated: false, dirty: false, promise: Promise.resolve(false) };
    read.promise = (async () => {
      let ok = false;
      let current = false;
      let followUp = false;
      let published: State | undefined;
      try {
        const state = await this.readState(read.path);
        // A scopeless snapshot carries every domain, so it stays relevant even
        // if the active view switched while the read was in flight; scoped
        // reads only cover their own path.
        current = !read.invalidated && (read.path === this.path || !state.scope);
        if (current && this.minimum && !atLeast(state.revision, this.minimum)) {
          // A read that overlapped an invalidation gets one immediate replacement.
          // If that replacement is still stale, use the normal recovery interval.
          followUp = read.floor !== this.minimum;
          this.healthy = false;
          current = false;
        }
        if (current) {
          if (valid(state.revision) && valid(this.last?.state.revision) && !atLeast(state.revision, this.last!.state.revision)) throw new Error("Получен устаревший снимок. Повторите обновление.");
          this.last = { path: read.path, state };
          this.healthy = true;
          published = state;
          this.publish(state, read.path);
          this.error("");
          ok = true;
        }
      } catch (error) {
        if (!read.invalidated && read.path === this.path) {
          this.healthy = false;
          this.error((error as Error).message);
        }
        // A failed pre-switch read still releases waiters that asked for
        // freshness without a minimum revision, instead of stalling them
        // until the 15 s deadline or a later read.
        current = !read.invalidated;
        if (current) ok = false;
      }
      if (current) {
        for (const waiter of this.waiters.values()) {
          // A failed read resolves every waiter it can release; a successful
          // read below a waiter's minimum keeps it waiting for the retry
          // this.refresh() schedules until the revision is reached.
          if (published && waiter.accepts(published) && (!waiter.minimum || atLeast(published.revision, waiter.minimum))) waiter.settle(true);
          else if (!ok) waiter.settle(false);
        }
      }
      if (this.running === read) {
        this.running = undefined;
        if (read.dirty || followUp) void this.refresh();
      }
      return ok;
    })();
    this.running = read;
    return read.promise;
  };
  confirm(minimum?: string, accepts: (state: State) => boolean = () => true): Promise<boolean> {
    if (valid(minimum) && this.covers(minimum) && this.last && accepts(this.last.state)) return Promise.resolve(true);
    const epoch = ++this.epoch;
    return new Promise((resolve) => {
      const settle = (ok: boolean) => { clearTimeout(timeout); this.waiters.delete(epoch); resolve(ok); };
      const timeout = setTimeout(() => settle(false), 15000);
      this.waiters.set(epoch, { minimum: valid(minimum) ? minimum : undefined, accepts, settle });
      void this.refresh(false, true, minimum);
    });
  }
  // A scopeless snapshot already carries every domain, so switching views only
  // refetches once scoped reads have started.
  retarget(path: string) {
    if (this.path === path) return false;
    this.path = path;
    return !this.last || !!this.last.state.scope;
  }
}

export function mergeSnapshot(previous: State | undefined, next: State): State {
  if (!next.scope || !previous || previous.me.id !== next.me.id || previous.me.teacher !== next.me.teacher || previous.me.root !== next.me.root) return next;
  const merged = { ...previous, ...next };
  const keep = (keys: (keyof State)[]) => { for (const key of keys) Object.assign(merged, { [key]: previous[key] }); };
  switch (next.scope.view) {
    case "events": keep(["labs", "grades", "grade_summaries", "grade_statistics", "lab_statistics", "audit"]); break;
    case "board": keep(["events", "entries", "audit"]); break;
    case "statistics": keep(["events", "entries", "audit"]); break;
    case "admin": keep(["events", "entries", "labs", "grades", "grade_summaries", "grade_statistics", "lab_statistics"]); break;
    case "group": keep(["events", "entries", "labs", "grades", "grade_summaries", "grade_statistics", "lab_statistics", "audit"]); break;
  }
  return merged;
}
