-- Restore the indexes dropped in the .up migration, exactly as originally defined.

CREATE INDEX IF NOT EXISTS idx_kg_edge_contributing_sources_gin
  ON public.knowledge_graph_edge USING gin (contributing_sources);

CREATE INDEX IF NOT EXISTS idx_events_subject_name_lower
  ON public.events USING btree (lower(subject_name) text_pattern_ops)
  WHERE ((subject_name IS NOT NULL) AND (subject_name <> ''::text));

CREATE INDEX IF NOT EXISTS idx_anomaly_insights
  ON public.anomaly USING gin (insights);
