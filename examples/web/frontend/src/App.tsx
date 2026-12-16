import { useCallback, useEffect, useRef, useState } from "react";
import { ChatLayout, ChatList, Stack, Text } from "juce-ui";
import { ScenarioChat } from "./Chat";
import { TourOverlay, useTour } from "./Tour";
import { SCENARIOS, scenarioFromPath, type ScenarioId } from "./scenarios";

export function App() {
  const [route, setRoute] = useState<ScenarioId>(() =>
    scenarioFromPath(window.location.pathname),
  );
  const legendRef = useRef<HTMLDivElement>(null);
  const examplesRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    const onPop = () => setRoute(scenarioFromPath(window.location.pathname));
    window.addEventListener("popstate", onPop);
    return () => window.removeEventListener("popstate", onPop);
  }, []);

  const meta = SCENARIOS.find((s) => s.id === route) ?? SCENARIOS[0];
  const tour = useTour(meta, legendRef, examplesRef);

  const navigate = useCallback((id: string) => {
    const next = id as ScenarioId;
    if (window.location.pathname !== `/${next}`) {
      window.history.pushState(null, "", `/${next}`);
    }
    setRoute(next);
  }, []);

  return (
    <div className="shell">
      <div className="workspace">
        <div className="workspace-main">
          <ChatLayout
            sidebarSide="left"
            sidebarWidth={190}
            sidebar={
              <Stack gap="3" className="sidebar">
                <Text weight="semibold" className="brand">
                  gobellim
                </Text>
                <div ref={examplesRef}>
                  <ChatList
                    chats={SCENARIOS.map((s) => ({ id: s.id, title: s.title }))}
                    activeId={meta.id}
                    onSelect={navigate}
                    searchable={false}
                  />
                </div>
              </Stack>
            }
          >
            <div className="page">
              <ScenarioChat key={meta.id} meta={meta} />
            </div>
          </ChatLayout>
        </div>
        <div className="legend" ref={legendRef}>
          <h1>Легенда</h1>
          <dl className="legend-list">
            {meta.legend.map((point) => (
              <div key={point.label} className="legend-row">
                <dt>{point.label}</dt>
                <dd>{point.text}</dd>
              </div>
            ))}
          </dl>
        </div>
      </div>
      {tour ? (
        <TourOverlay
          rect={tour.rect}
          label={tour.step.label}
          placement={tour.step.placement}
        />
      ) : null}
    </div>
  );
}
