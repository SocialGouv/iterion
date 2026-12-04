import js from "@eslint/js";
import globals from "globals";
import tseslint from "typescript-eslint";
import hooks from "eslint-plugin-react-hooks";
export default tseslint.config({
  files: ["**/*.{ts,tsx,mjs}"],
  extends: [js.configs.recommended, ...tseslint.configs.recommended],
  languageOptions: { parserOptions: { tsconfigRootDir: import.meta.dirname }, globals: { ...globals.browser, ...globals.node } },
  plugins: { "react-hooks": hooks },
  rules: { "react-hooks/rules-of-hooks": "error" },
});
