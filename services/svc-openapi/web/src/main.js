import { createApp, h } from "vue";
import { createInertiaApp } from "@inertiajs/vue3";
import Console from "./Pages/Console.vue";

document.body.classList.add("pf-body");

const pages = {
  Console,
};

createInertiaApp({
  resolve: (name) => pages[name] || Console,
  setup({ el, App, props, plugin }) {
    createApp({ render: () => h(App, props) })
      .use(plugin)
      .mount(el);
  },
});
