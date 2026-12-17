import { createRoot } from "react-dom/client";
import "juce-ui/reset.css";
import "juce-ui/styles.css";
import "./index.css";
import { App } from "./App";

createRoot(document.getElementById("root")!).render(<App />);
