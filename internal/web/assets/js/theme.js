// The switch between light and dark. A cookie remembers it, so that the server sends the right page.
const root = document.documentElement, button = document.getElementById("btn-theme");

button?.addEventListener("click", () => {
  const dark = root.dataset.theme !== "dark";
  document.cookie = `theme=${dark ? "dark" : "light"}; path=/; max-age=31536000; SameSite=Lax`;
  const change = () => {
    root.dataset.theme = dark ? "dark" : "light";
    button.setAttribute("aria-checked", String(dark));
    document.querySelector('meta[name="theme-color"]').content = dark ? "#000000" : "#f5f5f7";
  };
  if (!document.startViewTransition || matchMedia("(prefers-reduced-motion: reduce)").matches) change();
  else document.startViewTransition(change).ready.catch(() => {});
});
