import fs from "node:fs";

import { expect, test } from "@playwright/test";

import { wsPath } from "../lib/state";
import { studio } from "../lib/paths";

// studio-ui.bots-gallery — `${studio()}/bots` lists what botregistry discovered on
// disk, `${studio()}/bots/:name` renders that bot's manifest, and `${studio()}/bots/new` runs
// the guided builder all the way to a bundle written to the filesystem.

test("gallery lists the discovered bots with their manifest metadata", async ({
  page,
}) => {
  await page.goto(studio("/bots"));

  const demo = page.getByRole("button", { name: /^Demo Fixture/ });
  await expect(demo).toBeVisible();
  await expect(demo).toContainText("demo-bot");
  await expect(demo).toContainText(
    "A deterministic tool+compute fixture used by the studio UI e2e suite.",
  );
  await expect(page.getByRole("button", { name: /^Launch Fixture/ })).toBeVisible();

  // The search box filters the discovered set, not a hardcoded list.
  await page.getByRole("searchbox", { name: "Search bots" }).fill("launch");
  await expect(page.getByRole("button", { name: /^Demo Fixture/ })).toHaveCount(0);
  await expect(page.getByRole("button", { name: /^Launch Fixture/ })).toBeVisible();
});

// <main> clips (each view owns its scroll): the gallery must scroll itself,
// or a short window hides every bot below the fold. Scrolled with the wheel,
// as a person does — a programmatic scrollIntoView would move even a
// clipped container.
test("the gallery scrolls to its last bot in a short window", async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 320 });
  await page.goto(studio("/bots"));

  // The card's own button, by its title: each card also carries an "Attach
  // <bot> to the assistant" grip whose name contains the bot's.
  const last = page.getByTitle(/'s bot page$/).last();
  await expect(last).toBeAttached();
  await expect(last).not.toBeInViewport();

  await page.getByRole("searchbox", { name: "Search bots" }).hover();
  for (let i = 0; i < 10; i++) await page.mouse.wheel(0, 400);
  await expect(last).toBeInViewport();
});

// A card at the grid's narrowest column (260px) still shows its bot's whole
// name: the status badges take their own row instead of squeezing the name
// into an ellipsis. jsdom has no layout, so this is judged in a browser.
test("a card at its narrowest still shows the bot's whole name", async ({ page }) => {
  await page.goto(studio("/bots"));
  const demo = page.getByRole("button", { name: /^Demo Fixture/ });
  await expect(demo).toBeVisible();
  await demo.locator("xpath=ancestor::ul[1]").evaluate((grid) => {
    (grid as HTMLElement).style.width = "260px";
  });

  const clipped = (el: Element) =>
    el.scrollWidth > el.clientWidth + 1 || el.scrollHeight > el.clientHeight + 1;
  for (const text of ["Demo Fixture", "demo-bot"]) {
    const name = demo.getByText(text, { exact: true }).first();
    await expect(name).toBeVisible();
    expect(await name.evaluate(clipped), `"${text}" is clipped`).toBe(false);
  }
});

test("bot home renders the manifest the registry read off disk", async ({
  page,
}) => {
  await page.goto(studio("/bots/demo-bot"));

  await expect(page.getByRole("heading", { name: "Demo Fixture" })).toBeVisible();
  await expect(page.getByText("v0.1.0")).toBeVisible();
  await expect(
    page.getByRole("textbox", { name: "Persona name (display_name)" }),
  ).toHaveValue("Demo Fixture");
  await expect(page.getByRole("textbox", { name: "Version" })).toHaveValue(
    "0.1.0",
  );
  // The workflow declares no vars, and the page says exactly that.
  await expect(page.getByText("This workflow declares no vars.")).toBeVisible();
});

test("guided builder writes a real bundle to the workspace", async ({
  page,
}) => {
  await page.goto(studio("/bots/new"));

  await page.getByRole("button", { name: /^Blank bot/ }).click();
  await page.getByRole("textbox", { name: "Name", exact: true }).fill("Scaffold Probe");
  await page
    .getByRole("textbox", { name: "Description", exact: true })
    .fill("Created by the studio UI e2e suite.");

  const create = page.getByRole("button", { name: "Create bot" });
  await expect(create).toBeEnabled();
  await create.click();

  // The builder's output is a bundle on disk — that is the observable
  // contract, not a toast.
  const dir = wsPath("bots", "scaffold-probe");
  await expect(async () => {
    expect(fs.existsSync(`${dir}/main.bot`)).toBeTruthy();
    expect(fs.existsSync(`${dir}/manifest.yaml`)).toBeTruthy();
  }).toPass();
  expect(fs.readFileSync(`${dir}/manifest.yaml`, "utf8")).toContain(
    "Scaffold Probe",
  );

  // …and the registry picks it up on the next gallery load.
  await page.goto(studio("/bots"));
  await expect(page.getByRole("button", { name: /^Scaffold Probe/ })).toBeVisible();
});
