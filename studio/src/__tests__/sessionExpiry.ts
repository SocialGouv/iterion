// A session bound the clock has not passed, as ISO instants: the sign-out
// tests answer /auth/me with a live session, and compare the bound the
// machine records against the same value. Both are computed once, here, so a
// test file reads one instant for its whole run. A bound written as a date
// passes until the calendar reaches it, and then every test that starts
// signed in fails together.

const YEAR_MS = 365 * 24 * 60 * 60 * 1000;

/** The bound of the signed-in session the tests answer /auth/me with. */
export const SESSION_EXPIRES_AT = new Date(Date.now() + YEAR_MS).toISOString();

/** A later, distinct bound: for a test that must show which of two bounds landed. */
export const LATER_EXPIRES_AT = new Date(Date.now() + 2 * YEAR_MS).toISOString();
