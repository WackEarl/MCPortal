// Applies the colour theme before the first paint and runs the sun/moon
// toggle in the header. Loaded without defer in <head>, so it must not touch
// the body.
"use strict";
(() => {
  // Marks that JavaScript runs, before the first paint: the toggle is shown
  // only then, because without JavaScript it would do nothing.
  document.documentElement.classList.add("js");

  const KEY = "mcportal-theme";
  const darkQuery = window.matchMedia("(prefers-color-scheme: dark)");
  // Set when a click cannot write to storage: the choice for this page.
  let memory = "";

  // The stored choice is "light" or "dark". Anything else means no choice
  // yet: follow the browser.
  function stored() {
    if (memory) return memory;
    try {
      const t = localStorage.getItem(KEY);
      return t === "light" || t === "dark" ? t : "";
    } catch (e) {
      return ""; // storage blocked
    }
  }

  function systemTheme() {
    return darkQuery.matches ? "dark" : "light";
  }

  // The theme on screen: the stored choice, else the browser's.
  function effective() {
    return stored() || systemTheme();
  }

  // theme-color follows the system via its media attribute. A manual choice
  // overrides that: "all" always matches, "not all" never does.
  const themeColor = {
    light: document.querySelector('meta[name="theme-color"][media*="light"]'),
    dark: document.querySelector('meta[name="theme-color"][media*="dark"]'),
  };

  function apply(theme) {
    if (theme === "light" || theme === "dark") {
      document.documentElement.dataset.theme = theme;
    } else {
      delete document.documentElement.dataset.theme;
    }
    if (themeColor.light && themeColor.dark) {
      themeColor.light.media = theme === "dark" ? "not all" : theme === "light" ? "all" : "(prefers-color-scheme: light)";
      themeColor.dark.media = theme === "light" ? "not all" : theme === "dark" ? "all" : "(prefers-color-scheme: dark)";
    }
  }

  // The toggle shows the theme a click switches to: a moon in the light
  // theme, a sun in the dark theme. The icons themselves follow CSS; the
  // label tells assistive technology what the click does.
  function syncToggle() {
    const button = document.getElementById("theme-toggle");
    if (!button) return;
    const next = effective() === "dark" ? "light" : "dark";
    const label = "Switch to " + next + " theme";
    button.setAttribute("aria-label", label);
    button.setAttribute("title", label);
  }

  apply(stored());

  document.addEventListener("DOMContentLoaded", () => {
    syncToggle();
    const button = document.getElementById("theme-toggle");
    if (!button) return;
    button.addEventListener("click", () => {
      const theme = effective() === "dark" ? "light" : "dark";
      try {
        localStorage.setItem(KEY, theme);
        memory = "";
      } catch (e) {
        // storage blocked: the choice lasts for this page only
        memory = theme;
      }
      apply(theme);
      syncToggle();
    });
  });

  // Without a stored choice the page follows the browser, also when it
  // changes while the page is open.
  darkQuery.addEventListener("change", () => {
    if (!stored()) syncToggle();
  });

  // Keep other open tabs in sync.
  window.addEventListener("storage", (e) => {
    if (e.key === KEY || e.key === null) { // null: the other tab cleared storage
      apply(stored());
      syncToggle();
    }
  });
})();
