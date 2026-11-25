import { test, expect, type APIRequestContext } from "@playwright/test";
import type { State } from "../src/types";

// Integration project only: fresh disposable demo app/DB supplied by the parent
// validation run. Never point this suite at the owner's preserved sandbox.
async function fixture(request: APIRequestContext, baseURL: string) {
  expect(["127.0.0.1", "localhost", "[::1]"]).toContain(
    new URL(baseURL).hostname,
  );
  expect(await (await request.get("/api/config")).json()).toMatchObject({
    dev_auth: true,
  });
  const read = async (user = 1001): Promise<State> => {
    const response = await request.get("/api/state", {
      headers: { "X-Dev-User": String(user) },
    });
    expect(response.ok(), await response.text()).toBeTruthy();
    return response.json();
  };
  const post = (body: Record<string, unknown>, user = 1001) =>
    request.post("/api/command", {
      headers: {
        "X-Dev-User": String(user),
        "Idempotency-Key": crypto.randomUUID(),
      },
      data: body,
    });
  const command = async (body: Record<string, unknown>, user = 1001) => {
    const response = await post(body, user);
    expect(response.ok(), await response.text()).toBeTruthy();
  };
  return { read, post, command };
}

test("real API rejects recalled entry's stale finish/skip tokens and UI sends current call version", async ({
  page,
  request,
  baseURL,
}) => {
  const { read, post, command } = await fixture(request, baseURL!);
  const name = `Call version UI ${crypto.randomUUID()}`;
  const initial = await read();
  let user: number;
  do {
    user =
      Number.parseInt(
        crypto.randomUUID().replaceAll("-", "").slice(0, 12),
        16,
      ) + 1_000_000_000_000;
  } while (initial.users.some((item) => item.id === user));
  await command({ kind: "profile", name, group_id: 1 }, user);
  await command(
    {
      kind: "event_create",
      name,
      subject_id: 1,
      group_ids: [1],
      starts_at: new Date().toISOString(),
      duration: 10,
      strategy: "fifo",
    },
    2001,
  );
  const event = (await read()).events.find((event) => event.name === name)!;
  expect(event).toBeDefined();
  const called = async () =>
    (await read()).entries.find(
      (entry) => entry.event_id === event.id && entry.state === "called",
    )!;
  try {
    await command(
      { kind: "event_action", event_id: event.id, action: "open" },
      2001,
    );
    await command({ kind: "join", event_id: event.id }, user);
    await command(
      { kind: "event_action", event_id: event.id, action: "start" },
      2001,
    );
    await command({ kind: "next", event_id: event.id }, 2001);
    const first = await called();
    expect(first.call_version).toBeGreaterThan(0);
    await command(
      {
        kind: "skip",
        event_id: event.id,
        id: first.id,
        call_version: first.call_version,
      },
      2001,
    );
    await command({ kind: "next", event_id: event.id }, 2001);
    const recalled = await called();
    expect(recalled.id).toBe(first.id);
    expect(recalled.call_version).toBeGreaterThan(first.call_version);
    for (const kind of ["skip", "finish"]) {
      // Explicitly stale: do not let any helper replace this token with current state.
      const response = await post(
        {
          kind,
          event_id: event.id,
          id: first.id,
          call_version: first.call_version,
        },
        2001,
      );
      expect(response.status(), await response.text()).toBe(409);
      expect((await called()).call_version).toBe(recalled.call_version);
    }
    await page.route("https://telegram.org/**", (route) => route.abort());
    await page.addInitScript(() => localStorage.setItem("dev-user", "2001"));
    await page.goto("/");
    await page
      .getByRole("button")
      .filter({ has: page.getByRole("heading", { name, exact: true }) })
      .click();
    const submitted = page.waitForRequest(
      (request) =>
        request.url().endsWith("/api/command") &&
        request.postDataJSON().kind === "finish",
    );
    await page
      .getByRole("button", { name: "Завершить приём", exact: true })
      .click();
    expect((await submitted).postDataJSON()).toEqual({
      kind: "finish",
      event_id: event.id,
      id: recalled.id,
      call_version: recalled.call_version,
    });
    await expect(page.locator(".current-student")).toHaveCount(0);
    expect(
      (await read()).entries.find((entry) => entry.id === first.id)?.state,
    ).toBe("completed");
  } finally {
    await command(
      { kind: "event_action", event_id: event.id, action: "complete" },
      2001,
    );
  }
});

test("real API concurrent lab metadata returns 409 without replacing the UI draft", async ({
  page,
  request,
  baseURL,
}) => {
  const { read, post, command } = await fixture(request, baseURL!);
  const name = `Metadata version UI ${crypto.randomUUID()}`;
  await command({ kind: "group", name });
  const group = (await read()).groups.find((item) => item.name === name)!;
  await command({ kind: "subject", name, group_ids: [group.id] });
  const subject = (await read()).subjects.find((item) => item.name === name)!;
  try {
    await command({
      kind: "lab",
      name,
      subject_id: subject.id,
      group_id: group.id,
      number: 1,
      weight: "1",
      required: true,
    });
    const lab = (await read()).labs.find(
      (item) => item.subject_id === subject.id && item.group_id === group.id,
    )!;
    expect(lab.version).toBeGreaterThan(0);
    await page.route("https://telegram.org/**", (route) => route.abort());
    await page.addInitScript(() => localStorage.setItem("dev-user", "1001"));
    await page.goto("/");
    await page
      .getByRole("button", { name: "Управление root", exact: false })
      .click();
    await page
      .locator("nav")
      .getByRole("button", { name: "Ведомость", exact: true })
      .click();
    await page
      .getByRole("combobox", { name: /^Группа/ })
      .selectOption(String(group.id));
    await page
      .getByRole("combobox", { name: /^Предмет/ })
      .selectOption(String(subject.id));
    await page.locator(".lab-heading").filter({ hasText: name }).click();
    const dialog = page.getByRole("dialog", {
      name: "Редактировать работу",
      exact: true,
    });
    await dialog
      .getByLabel("Название", { exact: true })
      .fill("Preserve my draft");
    await command({
      kind: "lab",
      ...lab,
      name: "Concurrent winner",
      weight: "2",
      required: false,
    });
    const response = page.waitForResponse(
      (response) =>
        response.url().endsWith("/api/command") &&
        response.request().postDataJSON().kind === "lab",
    );
    await dialog
      .getByRole("button", { name: "Сохранить", exact: true })
      .click();
    expect((await response).status()).toBe(409);
    expect((await response).request().postDataJSON().version).toBe(lab.version);
    await expect(dialog.locator(".alert")).toBeVisible();
    await expect(dialog.getByLabel("Название", { exact: true })).toHaveValue(
      "Preserve my draft",
    );
    expect(
      (await read()).labs.find((item) => item.id === lab.id),
    ).toMatchObject({
      name: "Concurrent winner",
      weight: 2,
      required: false,
      version: lab.version + 1,
    });
    const stale = await post({ kind: "lab", ...lab, enabled: true });
    expect(stale.status()).toBe(409);
  } finally {
    for (const lab of (await read()).labs.filter(
      (lab) =>
        lab.group_id === group.id &&
        lab.subject_id === subject.id &&
        !lab.archived,
    ))
      await command({
        kind: "lab",
        ...lab,
        weight: lab.weight_text ?? String(lab.weight),
        enabled: true,
      });
    await command({ kind: "subject", id: subject.id, name, enabled: true });
    await command({ kind: "group", id: group.id, name, enabled: true });
  }
});
