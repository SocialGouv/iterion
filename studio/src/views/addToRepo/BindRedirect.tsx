import { Redirect, useSearch } from "wouter";

import { bindRedirectTarget } from "./model";

/** /integrations/bind — the retired bind wizard's address. Its links open the
 *  add-to-repo flow on the bot page (or the repo page) instead. */
export default function BindRedirect() {
  const search = useSearch();
  return <Redirect to={bindRedirectTarget(search)} replace />;
}
