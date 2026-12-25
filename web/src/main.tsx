import "@fontsource-variable/archivo/wdth.css";
import "./styles.css";
import { render } from "preact";
import { App } from "./app";
render(<App />, document.getElementById("app")!);

// iPhones only show a button as pressed (:active) on a page that listens for touches.
document.addEventListener("touchstart", () => undefined, { passive: true });

if ("serviceWorker" in navigator && import.meta.env.PROD) {
  navigator.serviceWorker.register("/sw.js").catch(() => undefined);
}
