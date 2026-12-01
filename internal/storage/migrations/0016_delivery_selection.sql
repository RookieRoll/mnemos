-- Preserve the selected output separately from trusted display confirmation.
ALTER TABLE delivery_events ADD COLUMN selected_ids TEXT NOT NULL DEFAULT '[]';
-- Earlier rows used displayed_ids for prepared output, even without a
-- receipt. Preserve that selection while removing the unsupported claim.
UPDATE delivery_events SET selected_ids = displayed_ids;
UPDATE delivery_events SET displayed_ids = '[]' WHERE host_confirmed = 0;
