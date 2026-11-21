import { test, expect, Page } from "@playwright/test";
import { State } from "../src/types";

async function openGradebook(page: Page) {
  await page.route("https://telegram.org/**", (route) => route.abort());
  await page.addInitScript(() => localStorage.setItem("dev-user", "2001"));
  await page.goto("/");
  await page.getByRole("button", { name: "Ведомость", exact: true }).click();
  const subject = page.getByRole("combobox", { name: /^Предмет/ });
  await subject.selectOption("1");
  await expect(subject).toHaveValue("1");
  return page.getByLabel("Анна Морозова, ЛР 2");
}

async function remoteGrade(page: Page) {
  const headers = { "X-Dev-User": "2001" };
  const state: State = await (
    await page.request.get("/api/state", { headers })
  ).json();
  const grade = state.grades.find(
    (g) => g.student_id === 3002 && g.lab_id === 2,
  );
  const value = grade?.value === 5 ? 4 : 5;
  const response = await page.request.post("/api/command", {
    headers: { ...headers, "Idempotency-Key": crypto.randomUUID() },
    data: {
      kind: "grade",
      user_id: 3002,
      lab_id: 2,
      value,
      version: grade?.version || 0,
    },
  });
  expect(response.ok(), await response.text()).toBeTruthy();
  return String(value);
}

test("startup recovers when the first configuration request fails", async ({
  page,
}) => {
  let attempts = 0;
  await page.route("**/api/config", (route) =>
    ++attempts === 1
      ? route.fulfill({ status: 503, json: { error: "Temporary failure" } })
      : route.continue(),
  );
  const stream = page.waitForResponse(
    (r) => r.url().endsWith("/api/updates") && r.ok(),
  );
  await openGradebook(page);
  await stream;
  expect(attempts).toBe(2);
});

test("SSE updates another open gradebook without navigation or polling", async ({
  page,
  browser,
}) => {
  // Disable only the 3-second fallback: this test must depend on the real stream.
  await page.addInitScript(() => {
    const original = window.setInterval.bind(window);
    window.setInterval = ((
      handler: TimerHandler,
      timeout?: number,
      ...args: any[]
    ) =>
      timeout === 3000
        ? 0
        : original(handler, timeout, ...args)) as typeof window.setInterval;
  });
  const stream = page.waitForResponse((r) => r.url().endsWith("/api/updates"));
  const viewer = await openGradebook(page);
  expect((await stream).headers()["content-type"]).toContain(
    "text/event-stream",
  );
  const streamRequest = (await stream).request();
  expect(streamRequest.headers()["x-dev-user"]).toBe("2001");
  expect(streamRequest.url()).not.toContain("?");
  await page.evaluate(
    () => ((window as any).__realtimeDocument = "same-document"),
  );
  const other = await browser.newContext({
    baseURL: test.info().project.use.baseURL,
  });
  const editor = await other.newPage();
  try {
    const cell = await openGradebook(editor);
    const value = (await cell.inputValue()) === "5" ? "4" : "5";
    await cell.selectOption(value);
    await expect(cell).toBeEnabled();
    await expect(viewer).toHaveValue(value, { timeout: 2000 });
    expect(await page.evaluate(() => (window as any).__realtimeDocument)).toBe(
      "same-document",
    );
  } finally {
    await other.close();
  }
});

test("real SSE refreshes only the affected view", async ({ page, context }) => {
  await context.addInitScript(() => {
    const original = window.setInterval.bind(window);
    window.setInterval = ((handler: TimerHandler, timeout?: number, ...args: unknown[]) =>
      timeout === 3000 ? 0 : original(handler, timeout, ...args)) as typeof window.setInterval;
  });
  const events = await context.newPage();
  const observe = (tab: Page) => {
    let reads = 0;
    tab.on("request", (request) => {
      if (new URL(request.url()).pathname === "/api/state") reads++;
    });
    return () => reads;
  };
  const boardReads = observe(page);
  const eventReads = observe(events);
  const headers = { "X-Dev-User": "2001" };
  const command = async (data: object) => {
    const response = await page.request.post("/api/command", {
      headers: { ...headers, "Idempotency-Key": crypto.randomUUID() },
      data,
    });
    expect(response.ok(), await response.text()).toBeTruthy();
  };
  const name = `SSE scope ${crypto.randomUUID()}`;
  await events.route("https://telegram.org/**", (route) => route.abort());
  await events.addInitScript(() => localStorage.setItem("dev-user", "2001"));
  const connected = events.waitForResponse((r) => r.url().endsWith("/api/updates") && r.ok());
  await events.goto("/");
  await events.getByRole("button", { name: "События", exact: true }).click();
  await connected;
  const cell = await openGradebook(page);
  await expect(cell).toBeVisible();
  await command({ kind: "event_create", name, subject_id: 1, group_ids: [1], starts_at: new Date().toISOString(), strategy: "fifo", duration: 10 });
  await expect(events.getByRole("heading", { name, exact: true })).toBeVisible();
  const state: State = await (await page.request.get("/api/state?view=events", { headers })).json();
  const event = state.events.find((event) => event.name === name)!;
  try {
    const beforeGrade = { board: boardReads(), events: eventReads() };
    let started = performance.now();
    const value = await remoteGrade(page);
    await expect(cell).toHaveValue(value, { timeout: 2000 });
    const gradeMs = performance.now() - started;
    const afterGrade = { board: boardReads(), events: eventReads() };
    expect(afterGrade.board - beforeGrade.board).toBe(1);
    expect(afterGrade.events - beforeGrade.events).toBe(0);

    const renamed = name + " updated";
    started = performance.now();
    await command({ kind: "event_update", event_id: event.id, name: renamed, starts_at: event.starts_at, duration: 10 });
    await expect(events.getByRole("heading", { name: renamed, exact: true })).toBeVisible({ timeout: 2000 });
    expect(boardReads() - afterGrade.board).toBe(0);
    expect(eventReads() - afterGrade.events).toBe(1);
    await test.info().attach("SSE command-to-visible timings", {
      body: JSON.stringify({ gradeMs, queueMs: performance.now() - started }),
      contentType: "application/json",
    });
  } finally {
    await command({ kind: "event_action", event_id: event.id, action: "cancel" });
  }
});

test("unavailable SSE falls back to polling", async ({ page }) => {
  await page.route("**/api/updates", (route) => route.fulfill({ status: 503 }));
  const cell = await openGradebook(page);
  const value = await remoteGrade(page);
  await expect(cell).toHaveValue(value, { timeout: 5000 });
});

test("returning online reconnects and catches up after a missed change", async ({
  page,
  context,
  browser,
}) => {
  const cell = await openGradebook(page);
  await context.setOffline(true);
  const other = await browser.newContext({
    baseURL: test.info().project.use.baseURL,
  });
  const remote = await other.newPage();
  try {
    const value = await remoteGrade(remote);
    const reconnected = page.waitForResponse(
      (r) => r.url().endsWith("/api/updates") && r.ok(),
    );
    await context.setOffline(false);
    await reconnected;
    await expect(cell).toHaveValue(value, { timeout: 2000 });
    // The same handler also runs on Telegram activation / visibility restoration.
    const resumed = page.waitForResponse(
      (r) => r.url().endsWith("/api/updates") && r.ok(),
    );
    await page.evaluate(() =>
      document.dispatchEvent(new Event("visibilitychange")),
    );
    await resumed;
    await expect(cell).toHaveValue(value);
  } finally {
    await context.setOffline(false);
    await other.close();
  }
});
