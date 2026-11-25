import { test, expect, type Page } from "@playwright/test";
import type { State } from "../src/types";

type AuditAPI = {
  state: State;
  failReads: number;
  failState: boolean;
  delay: number;
  holdReads: boolean;
  holdCommand: boolean;
  loseCommand: boolean;
  changes: boolean;
  reads: number;
  active: number;
  maxActive: number;
  commits: number;
  commands: { body: Record<string, any>; key: string }[];
  releaseReads: () => void;
  releaseNextRead: () => void;
  releaseLastRead: () => void;
  releaseCommand: () => void;
  change: () => void;
};
declare global {
  interface Window {
    auditAPI: AuditAPI;
  }
}

function snapshot(): State {
  const me = { id: 2001, name: "Audit teacher", group_id: null, teacher: true };
  return {
    me,
    users: [
      me,
      { id: 3001, name: "Audit student", group_id: 1, teacher: false },
    ],
    groups: [{ id: 1, name: "Audit group", archived: false }],
    subjects: [{ id: 1, name: "Audit subject", archived: false }],
    subject_groups: [{ subject_id: 1, group_id: 1 }],
    assignments: [],
    audit: [],
    labs: [1, 3].map((number) => ({
      id: number,
      version: 1,
      subject_id: 1,
      group_id: 1,
      number,
      name: `Lab ${number}`,
      archived: false,
      weight: 1,
      required: true,
    })),
    grades: [{ student_id: 3001, lab_id: 1, value: 4, version: 1 }],
    grade_summaries: [
      {
        student_id: 3001,
        subject_id: 1,
        group_id: 1,
        average: 3,
        final_hint: null,
        required_total: 2,
        required_passed: 1,
      },
    ],
    events: [],
    entries: [],
  };
}

// Every API is implemented in memory, all external requests are blocked. Reads
// capture at START, just like a backend snapshot; delayed reads can be stale.
async function open(page: Page, state = snapshot(), failReads = 0) {
  const origin = new URL(test.info().project.use.baseURL as string).origin;
  await page.route("**/*", (route) => {
    const url = new URL(route.request().url());
    return url.origin === origin && !url.pathname.startsWith("/api/")
      ? route.continue()
      : route.abort();
  });
  const now = new Date("2030-01-01T10:00:00Z");
  await page.clock.install({ time: now });
  await page.clock.pauseAt(now);
  await page.addInitScript(
    ({ state, failReads }) => {
      localStorage.setItem("dev-user", String(state.me.id));
      const original = window.fetch.bind(window);
      let stream: ReadableStreamDefaultController<Uint8Array>;
      const releases: (() => void)[] = [];
      const results = new Map<string, string>();
      const api: AuditAPI = (window.auditAPI = {
        state,
        failReads,
        failState: false,
        delay: 0,
        holdReads: false,
        holdCommand: false,
        loseCommand: false,
        changes: false,
        reads: 0,
        active: 0,
        maxActive: 0,
        commits: 0,
        commands: [],
        releaseReads: () => releases.splice(0).forEach((release) => release()),
        releaseNextRead: () => releases.shift()?.(),
        releaseLastRead: () => releases.pop()?.(),
        releaseCommand: () => {},
        change: () =>
          stream?.enqueue(
            new TextEncoder().encode("event: change\ndata: {}\n\n"),
          ),
      });
      const json = (data: unknown, status = 200) =>
        new Response(JSON.stringify(data), {
          status,
          headers: { "Content-Type": "application/json" },
        });
      const wait = (signal?: AbortSignal | null, ms?: number) => {
        let release!: () => void;
        const promise = new Promise<void>((resolve, reject) => {
          let timer: ReturnType<typeof setTimeout> | undefined;
          const abort = () => {
            clearTimeout(timer);
            reject(new DOMException("Aborted", "AbortError"));
          };
          release = () => {
            clearTimeout(timer);
            signal?.removeEventListener("abort", abort);
            resolve();
          };
          if (signal?.aborted) abort();
          else signal?.addEventListener("abort", abort, { once: true });
          if (ms !== undefined) timer = setTimeout(release, ms);
        });
        return { promise, release };
      };
      window.fetch = async (input, init) => {
        const url = new URL(
          input instanceof Request ? input.url : String(input),
          location.href,
        );
        if (url.origin !== location.origin)
          throw new Error("External fetch blocked");
        if (!url.pathname.startsWith("/api/")) return original(input, init);
        if (url.pathname === "/api/config") return json({ dev_auth: true });
        if (url.pathname === "/api/updates") {
          return new Response(
            new ReadableStream<Uint8Array>({
              start(controller) {
                stream = controller;
                api.change();
                const timer = setInterval(() => {
                  if (api.changes) api.change();
                  else
                    controller.enqueue(
                      new TextEncoder().encode(": heartbeat\n\n"),
                    );
                }, 1000);
                init?.signal?.addEventListener(
                  "abort",
                  () => {
                    clearInterval(timer);
                    controller.close();
                  },
                  { once: true },
                );
              },
            }),
            { headers: { "Content-Type": "text/event-stream" } },
          );
        }
        if (url.pathname === "/api/state") {
          api.reads++;
          api.active++;
          api.maxActive = Math.max(api.maxActive, api.active);
          const captured = structuredClone(state);
          const fail = api.failState || api.failReads-- > 0;
          try {
            if (api.holdReads || api.delay) {
              const held = wait(
                init?.signal,
                api.holdReads ? undefined : api.delay,
              );
              releases.push(held.release);
              await held.promise;
            }
            return fail
              ? json({ error: "State unavailable" }, 503)
              : json(captured);
          } finally {
            api.active--;
          }
        }
        if (url.pathname === "/api/command") {
          const text = String(init?.body);
          const body = JSON.parse(text);
          const key = new Headers(init?.headers).get("Idempotency-Key")!;
          api.commands.push({ body, key });
          if (api.holdCommand) {
            const held = wait(init?.signal);
            api.releaseCommand = held.release;
            await held.promise;
          }
          if (results.has(key))
            return results.get(key) === text
              ? json({ ok: true })
              : json({ error: "Key/body mismatch" }, 409);
          if (body.kind === "lab" && body.id) {
            const lab = state.labs.find((lab) => lab.id === body.id)!;
            if (body.version !== lab.version)
              return json(
                {
                  error:
                    "Работа изменена. Обновите данные и откройте форму заново.",
                },
                409,
              );
            Object.assign(lab, {
              name: body.name,
              number: body.number,
              weight: Number(body.weight),
              required: body.required,
              version: lab.version + 1,
            });
          } else if (body.kind === "grade") {
            const grade = state.grades.find(
              (grade) => grade.lab_id === body.lab_id,
            )!;
            grade.value = body.value;
            grade.version++;
            state.grade_summaries[0].average = 3.5;
          } else if (body.kind === "profile") {
            state.me.name = body.name;
            state.me.group_id = body.group_id;
          } else if (!["event_create", "lab"].includes(body.kind))
            throw new Error("Unexpected command");
          results.set(key, text);
          api.commits++;
          if (api.loseCommand) await wait(init?.signal).promise;
          return json({ ok: true });
        }
        throw new Error(`Unmocked API: ${url.pathname}`);
      };
    },
    { state, failReads },
  );
  await page.goto("/");
}
async function grades(page: Page) {
  await page
    .locator("nav")
    .getByRole("button", { name: "Ведомость", exact: true })
    .click();
}
const cell = (page: Page) =>
  page.getByLabel("Audit student, ЛР 1", { exact: true });
const save = (page: Page) =>
  page
    .getByRole("dialog")
    .getByRole("button", { name: "Сохранить", exact: true });
async function addEvent(page: Page, name: string) {
  await page
    .getByRole("button", { name: "Создать событие", exact: true })
    .click();
  await page
    .getByRole("dialog")
    .getByLabel("Название события", { exact: true })
    .fill(name);
  await page
    .getByRole("dialog")
    .getByLabel("Группы (можно выбрать несколько)", { exact: true })
    .selectOption("1");
  await page
    .getByRole("dialog")
    .getByLabel("Начало · московское время", { exact: true })
    .fill("2030-01-01T12:00");
}

test("healthy heartbeat stream retries both failed startup reads without navigation", async ({
  page,
}) => {
  await open(page, snapshot(), 2);
  await expect(
    page.getByText("State unavailable", { exact: true }),
  ).toBeVisible();
  await expect(
    page.getByRole("button", { name: "Попробовать ещё раз" }),
  ).toBeVisible();
  await page.clock.runFor(100);
  expect(await page.evaluate(() => window.auditAPI.reads)).toBe(2);
  await page.clock.runFor(3000);
  await expect(page.locator("nav")).toBeVisible();
  expect(await page.evaluate(() => window.auditAPI.reads)).toBe(3);
  await page.clock.runFor(120000);
  expect(await page.evaluate(() => window.auditAPI.reads)).toBe(3);
});

test("group assigned during onboarding synchronizes selector without replacing name draft", async ({
  page,
}) => {
  const state = snapshot();
  state.me = { id: 3001, name: "", teacher: false, group_id: null };
  await open(page, state);
  await page.getByLabel("Имя и фамилия").fill("My unsaved name");
  await page.evaluate(() => {
    window.auditAPI.state.me.group_id = 1;
    window.auditAPI.change();
  });
  await page.clock.runFor(100);
  await expect(page.getByLabel("Ваша группа")).toHaveValue("1");
  await expect(page.getByLabel("Ваша группа")).toBeDisabled();
  await expect(page.getByLabel("Имя и фамилия")).toHaveValue("My unsaved name");
  await page.getByRole("button", { name: "Продолжить" }).click();
  await expect(page.locator("nav")).toBeVisible();
  expect(await page.evaluate(() => window.auditAPI.commands[0].body)).toEqual({
    kind: "profile",
    name: "My unsaved name",
    group_id: 1,
  });
});

test("one-second SSE with two-second reads confirms grade and keeps reads bounded", async ({
  page,
}) => {
  await open(page);
  await grades(page);
  await page.clock.runFor(100);
  await page.evaluate(() => {
    Object.assign(window.auditAPI, {
      delay: 2000,
      changes: true,
      maxActive: 0,
    });
  });
  await cell(page).selectOption("5");
  await expect(cell(page)).toBeDisabled();
  await page.clock.runFor(2200);
  await expect(cell(page)).toBeEnabled();
  await expect(cell(page)).toHaveValue("5");
  await expect(
    page.locator("tbody tr").first().locator("td").filter({ hasText: "3,50" }),
  ).toHaveCount(1);
  await page.clock.runFor(60000);
  const result = await page.evaluate(() => ({
    reads: window.auditAPI.reads,
    max: window.auditAPI.maxActive,
    commits: window.auditAPI.commits,
  }));
  expect(result.reads).toBeLessThan(40);
  expect(result.max).toBe(1);
  expect(result.commits).toBe(1);
});

test("pre-write snapshot cannot release pending grade or restore its old value", async ({
  page,
}) => {
  await open(page);
  await grades(page);
  await page.clock.runFor(100);
  await page.evaluate(() => {
    window.auditAPI.holdReads = true;
    window.auditAPI.change();
  });
  await page.clock.runFor(100);
  await expect.poll(() => page.evaluate(() => window.auditAPI.active)).toBe(1);
  await cell(page).selectOption("5");
  await expect.poll(() => page.evaluate(() => window.auditAPI.active)).toBe(2);
  await expect(cell(page)).toBeDisabled();
  await page.evaluate(() => window.auditAPI.releaseNextRead());
  await expect.poll(() => page.evaluate(() => window.auditAPI.active)).toBe(1);
  await expect(cell(page)).toBeDisabled();
  await expect(cell(page)).toHaveValue("5");
  await expect(
    page.getByText("Есть несохранённые оценки", { exact: true }),
  ).toBeVisible();
  await page.evaluate(() => {
    window.auditAPI.holdReads = false;
    window.auditAPI.releaseReads();
  });
  await expect(cell(page)).toBeEnabled();
  await expect(cell(page)).toHaveValue("5");
  expect(await page.evaluate(() => window.auditAPI.commands)).toHaveLength(1);
});

for (const staleFirst of [false, true]) {
  test(`successor snapshot confirms both grade mutations with ${staleFirst ? "stale" : "fresh"} read completing first`, async ({
    page,
  }) => {
    const state = snapshot();
    state.grades.push({ student_id: 3001, lab_id: 3, value: 4, version: 1 });
    await open(page, state);
    await grades(page);
    await page.clock.runFor(100);
    const second = page.getByLabel("Audit student, ЛР 3", { exact: true });
    await page.evaluate(() => {
      window.auditAPI.holdReads = true;
    });
    await cell(page).selectOption("5");
    await expect
      .poll(() => page.evaluate(() => window.auditAPI.active))
      .toBe(1);
    await second.selectOption("3");
    await expect
      .poll(() => page.evaluate(() => window.auditAPI.active))
      .toBe(2);
    await expect(cell(page)).toBeDisabled();
    await expect(second).toBeDisabled();

    if (staleFirst) {
      await page.evaluate(() => window.auditAPI.releaseNextRead());
      await expect
        .poll(() => page.evaluate(() => window.auditAPI.active))
        .toBe(1);
      await expect(cell(page)).toBeDisabled();
      await expect(second).toBeDisabled();
      await expect(
        page.getByRole("button", { name: "Повторить", exact: true }),
      ).toHaveCount(0);
    }
    await page.evaluate(() => window.auditAPI.releaseLastRead());
    await expect(cell(page)).toBeEnabled();
    await expect(second).toBeEnabled();
    await expect(cell(page)).toHaveValue("5");
    await expect(second).toHaveValue("3");
    await expect(
      page.getByText("Есть несохранённые оценки", { exact: true }),
    ).toHaveCount(0);
    await expect(
      page.getByRole("button", { name: "Повторить", exact: true }),
    ).toHaveCount(0);
    // The fresh read must release BOTH cells even while the invalidated GET is
    // still held. Releasing it later must not restore B's pre-write value of 4.
    expect(await page.evaluate(() => window.auditAPI.active)).toBe(
      staleFirst ? 0 : 1,
    );
    await page.evaluate(() => {
      window.auditAPI.holdReads = false;
      window.auditAPI.releaseReads();
    });
    await expect
      .poll(() => page.evaluate(() => window.auditAPI.active))
      .toBe(0);
    await expect(second).toHaveValue("3");
    await page.clock.runFor(15001);
    await expect(cell(page)).toBeEnabled();
    await expect(second).toBeEnabled();
    await expect(
      page.getByRole("button", { name: "Повторить", exact: true }),
    ).toHaveCount(0);
    expect(await page.evaluate(() => window.auditAPI.commits)).toBe(2);
  });
}

test("superseded grade confirmations retain independent deadlines and retry after expiry", async ({
  page,
}) => {
  const state = snapshot();
  state.grades.push({ student_id: 3001, lab_id: 3, value: 4, version: 1 });
  await open(page, state);
  await grades(page);
  await page.clock.runFor(100);
  const second = page.getByLabel("Audit student, ЛР 3", { exact: true });
  await page.evaluate(() => {
    window.auditAPI.holdReads = true;
  });
  await cell(page).selectOption("5");
  await expect.poll(() => page.evaluate(() => window.auditAPI.active)).toBe(1);
  await page.clock.runFor(5000);
  await second.selectOption("3");
  await expect.poll(() => page.evaluate(() => window.auditAPI.active)).toBe(2);
  await page.clock.runFor(10001);
  await expect(
    page.getByRole("button", { name: "Повторить", exact: true }),
  ).toHaveCount(1);
  await expect(cell(page)).toBeDisabled();
  await expect(second).toBeDisabled();
  await page.evaluate(() => window.auditAPI.releaseLastRead());
  await expect(second).toBeEnabled();
  // A expired and was removed from the waiter map; fresh B cannot silently
  // discard A's pending error. Its explicit retry still reuses the saved key.
  await expect(cell(page)).toBeDisabled();
  await expect(
    page.getByRole("button", { name: "Повторить", exact: true }),
  ).toHaveCount(1);
  await page.evaluate(() => {
    window.auditAPI.holdReads = false;
    window.auditAPI.releaseReads();
  });
  await page.getByRole("button", { name: "Повторить", exact: true }).click();
  await expect(cell(page)).toBeEnabled();
  await expect(cell(page)).toHaveValue("5");
  await page.clock.runFor(5000);
  await expect(second).toBeEnabled();
  const result = await page.evaluate(() => ({
    commands: window.auditAPI.commands,
    commits: window.auditAPI.commits,
  }));
  expect(result.commands).toHaveLength(3);
  expect(result.commands[2]).toEqual(result.commands[0]);
  expect(result.commits).toBe(2);
});

for (const cancel of [false, true]) {
  test(`grade ${cancel ? "cancel" : "confirmation"} deadline preserves pending retry under SSE pressure`, async ({
    page,
  }) => {
    await open(page);
    await grades(page);
    await page.clock.runFor(100);
    await page.evaluate(() => {
      Object.assign(window.auditAPI, { failState: true });
    });
    await cell(page).selectOption("5");
    await expect(
      page.getByRole("button", { name: "Повторить", exact: true }),
    ).toBeVisible();
    await page.evaluate(() => {
      Object.assign(window.auditAPI, {
        failState: false,
        holdReads: true,
        changes: true,
      });
    });
    await page
      .getByRole("button", {
        name: cancel ? "Отменить правку" : "Повторить",
        exact: true,
      })
      .click();
    await expect
      .poll(() => page.evaluate(() => window.auditAPI.active))
      .toBe(1);
    await page.clock.runFor(15001);
    await expect(
      page.getByRole("button", { name: "Повторить", exact: true }),
    ).toBeVisible();
    await expect(cell(page)).toBeDisabled();
    await expect(
      page
        .getByRole("button", { name: "Повторить", exact: true })
        .locator(".."),
    ).toContainText(
      cancel
        ? "Не удалось обновить ведомость. Повторите отмену правки."
        : "Оценка сохранена, но ведомость не обновилась. Повторите проверку.",
    );
    await page.evaluate(() => {
      Object.assign(window.auditAPI, { holdReads: false, changes: false });
      window.auditAPI.releaseReads();
    });
    await page
      .getByRole("button", { name: "Отменить правку", exact: true })
      .click();
    await expect(cell(page)).toBeEnabled();
    await expect(cell(page)).toHaveValue("5");
    expect(await page.evaluate(() => window.auditAPI.commits)).toBe(1);
  });
}

for (const held of [false, true]) {
  test(`acknowledged create closes permanently when state ${held ? "times out" : "fails"}`, async ({
    page,
  }) => {
    await open(page);
    await page.clock.runFor(100);
    await addEvent(page, "Create exactly once");
    await page.evaluate((held) => {
      window.auditAPI.holdReads = held;
      window.auditAPI.failState = !held;
    }, held);
    await save(page).click();
    await expect(page.getByRole("dialog")).toHaveCount(0);
    if (held) await page.clock.runFor(15001);
    await expect(
      page.getByText(
        "Изменение сохранено, но данные не обновились. Повторите обновление.",
        { exact: true },
      ),
    ).toBeVisible();
    await expect(page.getByText("Сохранено", { exact: true })).toHaveCount(0);
    await expect(page.locator(".busy")).toHaveCount(0);
    expect(await page.evaluate(() => window.auditAPI.commands)).toHaveLength(1);
    const reads = await page.evaluate(() => window.auditAPI.reads);
    await page.evaluate(() => {
      Object.assign(window.auditAPI, { holdReads: false, failState: false });
      window.auditAPI.releaseReads();
    });
    await page.clock.runFor(3100);
    expect(await page.evaluate(() => window.auditAPI.reads)).toBeGreaterThan(
      reads,
    );
    await expect(
      page.getByRole("alert").filter({ hasText: "State unavailable" }),
    ).toHaveCount(0);
    expect(await page.evaluate(() => window.auditAPI.commands)).toHaveLength(1);
  });
}

test("unknown create response preserves exact key and body for retry", async ({
  page,
}) => {
  await open(page);
  await addEvent(page, "Unknown create");
  await page.evaluate(() => {
    window.auditAPI.loseCommand = true;
  });
  await save(page).click();
  await page.clock.runFor(15001);
  await expect(page.getByRole("dialog")).toContainText(
    "Результат команды неизвестен",
  );
  await expect(
    page.getByRole("dialog").getByLabel("Название события", { exact: true }),
  ).toBeDisabled();
  await expect(
    page.getByRole("dialog").getByLabel("Название события", { exact: true }),
  ).toHaveValue("Unknown create");
  await page.evaluate(() => {
    window.auditAPI.loseCommand = false;
  });
  await save(page).click();
  await expect(page.getByRole("dialog")).toHaveCount(0);
  const result = await page.evaluate(() => ({
    commands: window.auditAPI.commands,
    commits: window.auditAPI.commits,
  }));
  expect(result.commands).toHaveLength(2);
  expect(result.commands[1]).toEqual(result.commands[0]);
  expect(result.commits).toBe(1);
});

test("old submit completion cannot clear or reuse a newer modal draft", async ({
  page,
}) => {
  await open(page);
  await page.clock.runFor(100);
  await addEvent(page, "Old draft");
  await page.evaluate(() => {
    window.auditAPI.holdCommand = true;
  });
  await save(page).click();
  await expect
    .poll(() => page.evaluate(() => window.auditAPI.commands.length))
    .toBe(1);
  await page.evaluate(() => {
    window.auditAPI.state.subjects[0].name = "Renamed catalog";
    window.auditAPI.change();
  });
  await page.clock.runFor(100);
  await expect(page.getByRole("dialog")).toHaveCount(0);
  await addEvent(page, "New draft");
  await expect(save(page)).toBeEnabled();
  await page.evaluate(() => {
    window.auditAPI.holdCommand = false;
    window.auditAPI.releaseCommand();
  });
  await expect(page.locator(".busy")).toHaveCount(0);
  await expect(
    page.getByRole("dialog").getByLabel("Название события", { exact: true }),
  ).toHaveValue("New draft");
  await save(page).click();
  await expect(page.getByRole("dialog")).toHaveCount(0);
  expect(
    await page.evaluate(() => window.auditAPI.commands.map((c) => c.body.name)),
  ).toEqual(["Old draft", "New draft"]);
});

test("new lab uses maximum active number plus one and still permits editing", async ({
  page,
}) => {
  const state = snapshot();
  state.labs.push({ ...state.labs[0], id: 99, number: 99, archived: true });
  await open(page, state);
  await grades(page);
  await page
    .getByRole("button", { name: "Добавить работу", exact: true })
    .click();
  await expect(page.getByLabel("Номер", { exact: true })).toHaveValue("4");
  await page.getByLabel("Номер", { exact: true }).fill("2");
  await page
    .getByRole("dialog")
    .getByLabel("Название", { exact: true })
    .fill("Fill gap");
  await save(page).click();
  await expect(page.getByRole("dialog")).toHaveCount(0);
  expect(
    await page.evaluate(() => window.auditAPI.commands[0].body.number),
  ).toBe(2);
});

test("concurrent lab edit sends captured version and preserves draft on 409", async ({
  page,
}) => {
  await open(page);
  await grades(page);
  await page.locator(".lab-heading").filter({ hasText: "Lab 1" }).click();
  await page
    .getByRole("dialog")
    .getByLabel("Название", { exact: true })
    .fill("My metadata draft");
  await page.evaluate(() => {
    Object.assign(window.auditAPI.state.labs[0], {
      name: "Remote metadata",
      version: 2,
    });
    window.auditAPI.change();
  });
  await page.clock.runFor(100);
  await save(page).click();
  await expect(page.getByRole("dialog")).toContainText(
    "Обновите данные и откройте форму заново",
  );
  await expect(
    page.getByRole("dialog").getByLabel("Название", { exact: true }),
  ).toHaveValue("My metadata draft");
  expect(
    await page.evaluate(() => window.auditAPI.commands[0].body.version),
  ).toBe(1);
  expect(await page.evaluate(() => window.auditAPI.state.labs[0].name)).toBe(
    "Remote metadata",
  );
  expect(await page.evaluate(() => window.auditAPI.commits)).toBe(0);
});
