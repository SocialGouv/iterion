import { expect, test } from "@playwright/test";

// Real Studio application + API. Only the server fixture's forge is a local CAS file.
test.beforeEach(async ({ context }) => {
  const request = context.request;
  expect((await request.post("/api/auth/login", { data: { email: "pilot@example.test", password: "pilot-test-password-9" } })).status()).toBe(200);
  expect((await request.post("/api/auth/me/team/t1")).status()).toBe(200);
});
const endpoint = "/api/teams/t1/config-editor/shares/vigie/config";

test("Vigie: cookie session, projected fields, two editors, explicit conflict and persisted write", async ({ page, context }, info) => {
  await page.goto("/config-editor?bot=feed-watch&surface=json");
  const editorial = page.getByRole("textbox", { name: "categories › a11y › editorial" });
  await expect(editorial).toBeVisible();
  await expect(page.getByRole("textbox", { name: /digest_title/ })).toHaveCount(0);
  const requests: unknown[] = [];
  page.on("request", req => { if (req.method() === "PATCH" && req.url().endsWith(endpoint)) requests.push(req.postDataJSON()); });
  await editorial.fill("Synthèse locale du pilote navigateur");
  const second = await context.newPage();
  await second.goto("/config-editor?surface=json");
  await second.getByRole("textbox", { name: "feeds 1" }).fill("https://concurrent.example/rss");
  await second.getByRole("button", { name: "Save changes" }).click();
  await expect(second.getByText("Saved · 1 field updated")).toBeVisible();
  await page.getByRole("button", { name: "Save changes" }).click();
  await expect(page.getByRole("dialog")).toBeVisible();
  expect(requests).toHaveLength(1);
  await page.getByRole("button", { name: "Overwrite with mine" }).click();
  await expect(page.getByText("Saved · 1 field updated")).toBeVisible();
  await expect(page.getByRole("textbox", { name: "feeds 1" })).toHaveValue("https://concurrent.example/rss");
  const persisted = await (await context.request.get(endpoint)).json();
  expect(persisted.config.categories.a11y).toMatchObject({ feeds: ["https://concurrent.example/rss"], editorial: "Synthèse locale du pilote navigateur" });
  expect(requests).toHaveLength(2);
  const [first, retry] = requests as Array<{ sha: string; patch: unknown }>;
  expect(first!.sha).not.toBe(retry!.sha);
  expect(retry!.patch).toEqual({ categories: { a11y: { editorial: "Synthèse locale du pilote navigateur" } } });
  await page.screenshot({ path: info.outputPath("vigie-config-json.png"), fullPage: true });
  await page.reload();
  await expect(editorial).toHaveValue("Synthèse locale du pilote navigateur");
});

test("a failed lazy renderer falls back to native fields and the same save command", async ({ page }) => {
  await page.route("**/JsonShareFields.tsx*", route => route.abort());
  await page.goto("/config-editor?surface=json");
  await expect(page.getByText("Standard presentation restored")).toBeVisible();
  await page.getByRole("textbox", { name: "categories › a11y › editorial" }).fill("Fallback saved");
  await page.getByRole("button", { name: "Save changes" }).click();
  await expect(page.getByText("Saved · 1 field updated")).toBeVisible();
});

test("native access stays lazy and switching composition preserves the draft", async ({ page }) => {
  const modules: string[] = [];
  page.on("request", req => { if (/JsonShareFields|@json-render/.test(req.url())) modules.push(req.url()); });
  await page.goto("/config-editor");
  const field = page.getByRole("textbox", { name: "categories › a11y › editorial" });
  await expect(field).toBeVisible();
  expect(modules).toEqual([]);
  await page.goto("/config-editor?surface=json");
  await field.fill("Brouillon conservé pendant la bascule");
  await page.getByRole("button", { name: "Standard presentation", exact: true }).click();
  await expect(field).toHaveValue("Brouillon conservé pendant la bascule");
  await page.getByRole("button", { name: "Pilot presentation", exact: true }).click();
  await expect(field).toHaveValue("Brouillon conservé pendant la bascule");
  await expect.poll(() => modules.some(url => url.includes("JsonShareFields"))).toBe(true);
});
