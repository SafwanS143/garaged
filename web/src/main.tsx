import "@fontsource-variable/inter";
import "@fontsource/space-grotesk/600.css";
import "./styles.css";
import { render } from "preact";
import { App } from "./app";
import { LanSpike, lanSpikeWanted } from "./screens/LanSpike";

// The home-access test screen opens without signing in (and offline).
render(lanSpikeWanted() ? <LanSpike /> : <App />, document.getElementById("app")!);

if ("serviceWorker" in navigator && import.meta.env.PROD) {
  navigator.serviceWorker.register("/sw.js").catch(() => undefined);
}
