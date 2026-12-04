import { createApp, h } from "vue";
import { createInertiaApp } from "@inertiajs/vue3";
import ConsoleIndex from "./Pages/Console/Index.vue";

const pages = {
  "Console/Index": ConsoleIndex,
};

function ensureInertiaPageScript(id) {
  if (typeof document === "undefined") return;
  const existing = document.querySelector(`script[data-page="${id}"][type="application/json"]`);
  if (existing && existing.textContent && existing.textContent.trim()) return;
  const el = document.getElementById(id);
  const attr = el?.getAttribute("data-page");
  if (attr && attr.trim()) {
    const script = document.createElement("script");
    script.type = "application/json";
    script.setAttribute("data-page", id);
    script.textContent = attr;
    document.head.appendChild(script);
  }
}

ensureInertiaPageScript("app");

createInertiaApp({
  resolve: (name) => pages[name] || ConsoleIndex,
  setup({ el, App, props, plugin }) {
    if (typeof document !== "undefined") {
      document.body.classList.add("pf-body");
    }
    createApp({ render: () => h(App, props) })
      .use(plugin)
      .mount(el);
  },
});
