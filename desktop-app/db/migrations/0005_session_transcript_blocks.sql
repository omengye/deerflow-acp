CREATE TABLE `session_transcript_blocks` (
	`session_id` text NOT NULL,
	`position` integer NOT NULL,
	`turn_id` text,
	`after_message` integer NOT NULL,
	`data` text NOT NULL,
	PRIMARY KEY(`session_id`, `position`)
);
