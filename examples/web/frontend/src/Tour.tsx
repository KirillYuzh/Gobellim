import { useEffect, useState, type CSSProperties, type RefObject } from "react";
import type { ScenarioMeta } from "./scenarios";

type TourTarget = "legend" | "examples" | "suggestions";
type Placement = "left" | "right" | "top";

type Box = {
  left: number;
  top: number;
  width: number;
  height: number;
  right: number;
  bottom: number;
};

type TourStep = {
  target: TourTarget;
  label: string;
  duration: number;
  placement: Placement;
};

const TOUR_KEY = "gobellim-tour-seen";

const TOUR_STEPS: TourStep[] = [
  {
    target: "legend",
    label: "Легенда для примеров",
    duration: 3800,
    placement: "left",
  },
  {
    target: "examples",
    label: "Примеры",
    duration: 3200,
    placement: "right",
  },
  {
    target: "suggestions",
    label: "Отправьте сообщение для начала работы",
    duration: 4200,
    placement: "top",
  },
];

function findSuggestions(meta: ScenarioMeta): Element | null {
  const pane = document.querySelector(".page");
  if (!pane) return null;
  const buttons = Array.from(pane.querySelectorAll("button"));
  const button = buttons.find((b) =>
    meta.suggestions.includes((b.textContent ?? "").trim()),
  );
  return button?.parentElement ?? button ?? null;
}

// useTour runs the first-visit tour once and returns the current step with the
// highlighted element's box. The overlay blocks clicks while it plays.
export function useTour(
  meta: ScenarioMeta,
  legendRef: RefObject<HTMLDivElement | null>,
  examplesRef: RefObject<HTMLDivElement | null>,
): { step: TourStep; rect: Box | null } | null {
  const [index, setIndex] = useState<number | null>(null);
  const [rect, setRect] = useState<Box | null>(null);

  useEffect(() => {
    if (sessionStorage.getItem(TOUR_KEY) === "1") return;
    const timer = window.setTimeout(() => setIndex(0), 500);
    return () => window.clearTimeout(timer);
  }, []);

  useEffect(() => {
    if (index === null) return;
    const step = TOUR_STEPS[index];
    const measure = () => {
      const el =
        step.target === "legend"
          ? legendRef.current
          : step.target === "examples"
            ? examplesRef.current
            : findSuggestions(meta);
      if (!el) {
        setRect(null);
        return;
      }
      const r = el.getBoundingClientRect();
      setRect({
        left: r.left,
        top: r.top,
        width: r.width,
        height: r.height,
        right: r.right,
        bottom: r.bottom,
      });
    };
    const raf = requestAnimationFrame(measure);
    window.addEventListener("resize", measure);
    const timer = window.setTimeout(() => {
      if (index + 1 < TOUR_STEPS.length) {
        setIndex(index + 1);
      } else {
        sessionStorage.setItem(TOUR_KEY, "1");
        setIndex(null);
        setRect(null);
      }
    }, step.duration);
    return () => {
      cancelAnimationFrame(raf);
      window.removeEventListener("resize", measure);
      window.clearTimeout(timer);
    };
  }, [index, meta, legendRef, examplesRef]);

  return index === null ? null : { step: TOUR_STEPS[index], rect };
}

function TourArrow() {
  return (
    <span className="tour-arrow-wrap" aria-hidden="true">
      <svg className="tour-arrow" width="46" height="24" viewBox="0 0 46 24" fill="none">
        <path
          d="M2 12H40M30 4L40 12L30 20"
          stroke="currentColor"
          strokeWidth="2.5"
          strokeLinecap="round"
          strokeLinejoin="round"
        />
      </svg>
    </span>
  );
}

export function TourOverlay({
  label,
  placement,
  rect,
}: {
  label: string;
  placement: Placement;
  rect: Box | null;
}) {
  const vw = window.innerWidth;
  let style: CSSProperties = { left: 24, top: 24, width: 240 };
  if (rect) {
    if (placement === "left") {
      style = {
        left: Math.max(16, rect.left - 230 - 46),
        top: Math.max(16, rect.top + rect.height / 2 - 28),
        width: 230,
      };
    } else if (placement === "right") {
      style = {
        left: Math.min(vw - 230 - 16, rect.right + 46),
        top: Math.max(16, rect.top + rect.height / 2 - 28),
        width: 230,
      };
    } else {
      style = {
        left: Math.min(
          Math.max(16, rect.left + rect.width / 2 - 145),
          vw - 290 - 16,
        ),
        top: Math.max(16, rect.top - 120),
        width: 290,
      };
    }
  }
  return (
    <div className="tour" role="presentation">
      {rect ? (
        <div
          className="tour-hole"
          style={{
            left: rect.left - 8,
            top: rect.top - 8,
            width: rect.width + 16,
            height: rect.height + 16,
          }}
        />
      ) : (
        <div className="tour-shade" />
      )}
      <div className={`tour-tip tour-tip-${placement}`} style={style}>
        {placement === "right" ? <TourArrow /> : null}
        <span className="tour-label">{label}</span>
        {placement !== "right" ? <TourArrow /> : null}
      </div>
    </div>
  );
}
