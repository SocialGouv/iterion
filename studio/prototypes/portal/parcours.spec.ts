import { test, expect, type Page } from "@playwright/test";

const variants = ["native", "assistant", "json", "combined"];
async function begin(page: Page, variant: string) {
  await page.goto(`/?variant=${variant}`);
  await page.getByLabel("Upload reference").setInputFiles({ name: "veille.md", mimeType: "text/markdown", buffer: Buffer.from("# Veille\nUsages, risques, prochaines étapes.") });
  await page.getByLabel("Mission", { exact: true }).fill("Préparer une veille sur les agents permanents");
  await page.getByRole("button", { name: "Confier la mission", exact: true }).click();
  await expect(page.getByText("Lecture du document de référence…", { exact: false })).toBeVisible();
  await expect(page.getByLabel("Angle de la veille", { exact: false })).toBeVisible();
}
async function parameters(page: Page) {
  await page.getByLabel("Public du rapport", { exact: false }).selectOption("direction");
  await page.getByLabel("Angle de la veille", { exact: false }).fill("Interopérabilité et coûts");
}
for (const variant of variants) {
  test.describe(variant, () => {
    test("une mission refusée conserve son texte et se réessaie", async ({ page }) => {
      await page.goto(`/?variant=${variant}`);
      await page.getByLabel("Upload reference").setInputFiles({ name: "veille.md", mimeType: "text/markdown", buffer: Buffer.from("Veille") });
      await page.getByLabel("Mission", { exact: true }).fill("Ne pas perdre cette mission");
      await page.getByRole("button", { name: "Faire échouer la prochaine action" }).click();
      await page.getByRole("button", { name: "Confier la mission", exact: true }).click();
      await expect(page.getByRole("alert")).toContainText("Transmission simulée échouée");
      await expect(page.getByLabel("Mission", { exact: true })).toHaveValue("Ne pas perdre cette mission");
      await page.getByRole("button", { name: "Confier la mission", exact: true }).click();
      await expect(page.getByLabel("Angle de la veille", { exact: false })).toBeVisible();
    });
    test("parcours, retry, remontage et refus d’un double effet", async ({ page }, testInfo) => {
      const failures: string[] = [];
      const remote: string[] = [];
      page.on("pageerror", error => failures.push(error.message));
      page.on("request", request => { if (!request.url().startsWith("http://127.0.0.1:5193/") && !request.url().startsWith("data:")) remote.push(request.url()); });
      await begin(page, variant);
      await parameters(page);
      await page.getByRole("button", { name: "Faire échouer la prochaine action" }).click();
      await page.getByRole("button", { name: "Préparer le rapport", exact: true }).click();
      await expect(page.getByRole("alert")).toContainText("Transmission simulée échouée");
      await expect(page.getByLabel("Angle de la veille", { exact: false })).toHaveValue("Interopérabilité et coûts");
      await page.getByRole("button", { name: "Préparer le rapport", exact: true }).click();
      await expect(page.getByRole("button", { name: "Approuver le rapport", exact: true })).toBeVisible();
      expect(await page.getByRole("button", { name: "Approuver le rapport", exact: true }).evaluate(button => parseFloat(getComputedStyle(button).paddingLeft))).toBeGreaterThanOrEqual(8);
      await page.getByRole("button", { name: "Remonter l’interface" }).click();
      await expect(page.getByRole("heading", { name: "Rapport de veille", exact: true })).toBeVisible();
      await page.screenshot({ path: testInfo.outputPath(`${variant}-report.png`), fullPage: true });
      await page.getByRole("button", { name: "Simuler une coupure" }).click();
      await page.getByRole("button", { name: "Approuver le rapport", exact: true }).click();
      await expect(page.getByRole("alert")).toContainText("Transmission simulée échouée");
      await page.getByRole("button", { name: "Reconnecter", exact: true }).click();
      await page.getByRole("button", { name: "Approuver le rapport", exact: true }).dblclick();
      await expect(page.getByRole("status")).toContainText("Rapport approuvé");
      await page.getByRole("button", { name: "Rejouer une approbation obsolète" }).click();
      await page.getByText(/Journal des commandes/).click();
      await expect(page.getByRole("list", { name: "Commandes" }).getByText("approbation · acceptée · rapport validé", { exact: true })).toHaveCount(1);
      await expect(page.getByRole("list", { name: "Commandes" })).toContainText("approbation · refusée · action obsolète");
      expect(failures).toEqual([]);
      expect(remote).toEqual([]);
    });
    test("les brouillons locaux sont perdus au remontage, le transcript accepté demeure", async ({ page }) => {
      await begin(page, variant);
      await parameters(page);
      await page.getByRole("button", { name: "Remonter l’interface" }).click();
      await expect(page.getByLabel("Angle de la veille", { exact: false })).toHaveValue("");
      await expect(page.getByText("Préparer une veille sur les agents permanents", { exact: true })).toBeVisible();
    });
    test("formulaire invalide et largeur mobile", async ({ page }) => {
      await page.setViewportSize({ width: 375, height: 812 });
      await begin(page, variant);
      const submit = page.getByRole("button", { name: "Préparer le rapport", exact: true });
      if (variant === "json" || variant === "combined") {
        await submit.click();
        await expect(page.getByRole("alert")).toContainText("obligatoires");
      } else {
        await expect(submit).toBeDisabled();
      }
      await parameters(page);
      await submit.focus();
      await page.keyboard.press("Enter");
      await expect(page.getByRole("button", { name: "Approuver le rapport", exact: true })).toBeVisible();
      expect(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth)).toBe(true);
    });
  });
}
