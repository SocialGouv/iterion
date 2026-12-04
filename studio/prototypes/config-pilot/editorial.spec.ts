import { expect, test } from "@playwright/test";

test("Vigie: real thread, context-preserving satellites, comparison and reviewed config revision", async ({ page, context }, info) => {
  expect((await context.request.post("/api/auth/login", { data: { email: "editorial@example.test", password: "editorial-test-password-9" } })).status()).toBe(200);
  expect((await context.request.post("/api/auth/me/team/t1")).status()).toBe(200);
  await page.goto("/config-editor?bot=feed-watch");
  const draft = page.getByRole("textbox", { name: "Proposition ajustable" });
  await expect(draft).toBeVisible();
  await page.getByRole("textbox", { name: "Quel résultat souhaitez-vous améliorer ?" }).fill("Une veille plus concrète pour notre équipe");
  await page.getByRole("button", { name: "Proposer une amélioration" }).click();
  await expect(draft).toHaveValue("Des exemples concrets pour l’équipe.");
  await page.getByRole("heading", { name: "Améliorer la consigne avec Vigie" }).scrollIntoViewIfNeeded();
  await page.screenshot({ path: info.outputPath("vigie-editorial-thread.png"), fullPage: true });
  await draft.fill("Des exemples concrets et des conséquences pour notre équipe.");
  await page.getByRole("button", { name: "Configuration manuelle" }).click();
  await page.getByRole("button", { name: "Améliorer avec Vigie" }).click();
  await expect(draft).toHaveValue("Des exemples concrets et des conséquences pour notre équipe.");
  await page.getByText("Sources de cette veille", { exact: true }).click();
  await expect(draft).toHaveValue("Des exemples concrets et des conséquences pour notre équipe.");
  await page.getByRole("textbox", { name: "Un extrait représentatif pour essayer" }).fill("L’équipe a simplifié les formulaires en regroupant les erreurs près des champs. Les tests montrent moins d’abandons.");
  await page.getByRole("button", { name: "Prévisualiser l’effet" }).click();
  await expect(page.getByText("Conséquences concrètes pour l’équipe.", { exact: true })).toBeVisible();
  await page.screenshot({ path: info.outputPath("vigie-editorial-preview.png"), fullPage: true });
  await page.getByRole("button", { name: "Approuver cette consigne" }).click();
  await expect(page.getByText("Consigne approuvée", { exact: true })).toBeVisible();
  await page.reload();
  await expect(draft).toHaveValue("Des exemples concrets et des conséquences pour notre équipe.");
  await expect(page.getByText("Une veille plus concrète pour notre équipe", { exact: true })).toBeVisible();
  // The renderer is not the owner of the proposal or the approval command.
  const fallback = await context.newPage();
  await fallback.route("**/JsonEditorialCards.tsx*", route => route.abort());
  await fallback.goto("/config-editor?bot=feed-watch");
  await expect(fallback.getByRole("textbox", { name: "Proposition ajustable" })).toHaveValue("Des exemples concrets et des conséquences pour notre équipe.");
  await fallback.close();
});
