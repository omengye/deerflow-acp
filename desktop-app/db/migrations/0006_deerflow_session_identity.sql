ALTER TABLE `sessions` ADD `deerflow_session_id` text;
--> statement-breakpoint
UPDATE sessions SET deerflow_session_id = (
    SELECT CASE WHEN json_valid(data) THEN
        CASE WHEN json_extract(data, '$.provider_cursor.provider') = 'deerFlow'
            AND json_type(data, '$.provider_cursor.sessionId') = 'text'
            AND trim(json_extract(data, '$.provider_cursor.sessionId')) <> ''
        THEN json_extract(data, '$.provider_cursor.sessionId') END
    END FROM session_details WHERE session_id = sessions.id
) WHERE provider = 'deerFlow';
