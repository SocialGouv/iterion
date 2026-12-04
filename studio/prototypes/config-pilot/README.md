# Pilote de configuration connecté

`devbox run -- corepack pnpm -C studio pilot:config:check` depuis la racine.
Lance le Studio complet, les vrais handlers et une session de test ; seule
la forge est un fichier temporaire CAS. Aucun credential de production.
Voir le [bilan et les instructions d'utilisation](../../../docs/agents/orientation/config-json-pilot.md).

La commande nécessite les outils devbox, les dépendances Studio et Chromium,
et les ports 5194/5195 libres. Playwright gère le démarrage et le nettoyage. Le backend éphémère boucle uniquement sur 127.0.0.1.
Les preuves locales se trouvent dans `.iterion/config-pilot/`.

Le portail destiné aux utilisateurs finaux se vérifie avec
`ITERION_VIGIE_PORTAL=1 devbox run -- corepack pnpm -C studio exec playwright test --config prototypes/config-pilot/playwright.config.ts`.
Ce scénario se connecte avec `config_curator`, vérifie les refus de la console,
puis propose, prévisualise, approuve et recharge la veille ; captures bureau/mobile.
