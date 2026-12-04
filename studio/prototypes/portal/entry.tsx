declare const __PORTAL_SURFACE__: string;
if (__PORTAL_SURFACE__ === "rich" || (__PORTAL_SURFACE__ === "all" && new URLSearchParams(location.search).get("suite") === "rich")) {
  void import("./rich-main");
} else {
  void import("./main");
}
