import { expect, test } from "@playwright/test";
import { Snapshots } from "../src/snapshots";
import type { State } from "../src/types";

function fixture() {
  const published: State[] = [];
  const reads: ((state: State) => void)[] = [];
  const snapshots = new Snapshots(
    (state) => published.push(state),
    () => {},
    () => new Promise<State>((resolve) => reads.push(resolve)),
  );
  return { snapshots, published, reads };
}

function snapshot(revision?: string, view = "events", subject_id = 1): State {
  return { revision, scope: { view, subject_id, group_id: 1 } } as State;
}

test("an overlapping response below the SSE floor is never published", async () => {
  const { snapshots, published, reads } = fixture();
  const first = snapshots.refresh();
  const invalidation = snapshots.invalidate(false, { revision: "12" });
  reads[0](snapshot("11"));
  expect(await first).toBe(false);
  await invalidation;
  expect(published).toEqual([]);
  expect(reads).toHaveLength(2);
  const followUp = snapshots.refresh();
  reads[1](snapshot());
  expect(await followUp).toBe(false);
  expect(reads).toHaveLength(2);
  expect(snapshots.healthy).toBe(false);
  const recovery = snapshots.refresh();
  reads[2](snapshot("12"));
  expect(await recovery).toBe(true);
  expect(published.map(({ revision }) => revision)).toEqual(["12"]);
});

test("grade-only SSE skips an up-to-date queue but not a board or forced recovery", async () => {
  const { snapshots, reads } = fixture();
  const initial = snapshots.refresh();
  reads[0](snapshot("10"));
  await initial;
  expect(await snapshots.invalidate(false, { revision: "11", domain: "grades" })).toBe(true);
  expect(reads).toHaveLength(1);

  const recovery = snapshots.invalidate(true, { revision: "11", domain: "grades", force: true });
  expect(reads).toHaveLength(2);
  reads[1](snapshot("11"));
  await recovery;

  snapshots.retarget("state?view=board&subject_id=1&group_id=1");
  const board = snapshots.refresh();
  reads[2](snapshot("11", "board"));
  await board;
  expect(await snapshots.invalidate(false, { revision: "12", domain: "queue" })).toBe(true);
  expect(reads).toHaveLength(3);
  const changed = snapshots.invalidate(false, { revision: "13", domain: "grades" });
  expect(reads).toHaveLength(4);
  reads[3](snapshot("13", "board"));
  expect(await changed).toBe(true);
});

test("a grade confirmation waits for the edited pair after navigation", async () => {
  const { snapshots, reads } = fixture();
  let settled = false;
  const confirmed = snapshots.confirm("12", ({ scope }) =>
    scope?.view === "board" && scope.subject_id === 1 && scope.group_id === 1,
  ).then((ok) => { settled = true; return ok; });
  const events = snapshots.refresh();
  reads[0](snapshot("12"));
  await events;
  expect(settled).toBe(false);
  snapshots.retarget("state?view=board&subject_id=2&group_id=1");
  const other = snapshots.refresh();
  reads[1](snapshot("13", "board", 2));
  await other;
  expect(settled).toBe(false);
  snapshots.retarget("state?view=board&subject_id=1&group_id=1");
  const target = snapshots.refresh();
  reads[2](snapshot("13", "board"));
  await target;
  expect(await confirmed).toBe(true);
});
