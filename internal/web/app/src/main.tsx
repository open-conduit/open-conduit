import { createRoot } from "react-dom/client";
import { App } from "./app.tsx";
import type { View } from "./types.ts";

const root = document.getElementById("view");
const data = document.getElementById("view-data");
if (root && data?.textContent) {
  createRoot(root).render(<App first={JSON.parse(data.textContent) as View} />);
}
