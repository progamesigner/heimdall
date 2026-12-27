-- Residents, tasks, questions, answers and notices become agents, assignments and messages.
-- Sequence numbers and record IDs stay, so cursors, acknowledgements and replies still match.
ALTER TABLE event_subs RENAME COLUMN resident TO agent;
ALTER TABLE verified_callbacks RENAME COLUMN resident TO agent;
ALTER TABLE oauth_grants RENAME COLUMN resident TO agent;
ALTER TABLE wake_secrets RENAME COLUMN resident TO agent;
DROP INDEX event_subs_resident;
CREATE INDEX event_subs_agent ON event_subs (agent);

-- An answer's data names only its question, so look up who asked and about what.
CREATE TEMP TABLE asked AS
SELECT json_extract(data, '$.id') AS id, actor, json_extract(data, '$.taskId') AS task
FROM events WHERE type = 'question.asked';
CREATE INDEX temp.asked_id ON asked (id);

-- json_patch drops members whose new value is null, so absent fields stay absent.
UPDATE events SET type = 'message.sent', data = json_patch(json_remove(data, '$.answer', '$.idem'), json_object(
	'id', json_extract(data, '$.id') || '-answer', 'kind', 'reply', 'content', json_extract(data, '$.answer'),
	'to', json_array((SELECT actor FROM asked WHERE id = json_extract(data, '$.id'))),
	'replyTo', json_extract(data, '$.id'), 'assignmentId', (SELECT task FROM asked WHERE id = json_extract(data, '$.id'))))
WHERE type = 'question.answered';

UPDATE events SET data = json_patch(json_remove(data, '$.text', '$.taskId', '$.idem'), json_object(
	'kind', 'message', 'content', json_extract(data, '$.text'), 'to', json_array(json_extract(data, '$.to')),
	'assignmentId', json_extract(data, '$.taskId')))
WHERE type = 'message.sent' AND json_type(data, '$.to') = 'text';

UPDATE events SET type = 'message.sent', data = json_patch(json_remove(data, '$.text', '$.taskId', '$.idem'), json_object(
	'kind', 'question', 'content', json_extract(data, '$.text'), 'to', json_array('owner'),
	'assignmentId', json_extract(data, '$.taskId')))
WHERE type = 'question.asked';

UPDATE events SET type = 'message.sent', data = json_patch(json_remove(data, '$.body', '$.idem'), json_object(
	'kind', 'notice', 'content', json_extract(data, '$.body'), 'to', json_array('owner')))
WHERE type = 'notice.posted';

UPDATE events SET type = 'message.dismissed' WHERE type = 'notice.dismissed';

UPDATE events SET type = 'assignment.created', data = json_patch(json_remove(data, '$.body', '$.idem'), json_object(
	'kind', 'assignment', 'content', json_extract(data, '$.body'), 'to', json_array(json_extract(data, '$.to'))))
WHERE type = 'task.created';

UPDATE events SET type = 'assignment.updated' WHERE type = 'task.status';

-- request_approval keeps its name and arguments, so its retry keys keep working.
UPDATE events SET data = json_patch(json_remove(data, '$.taskId', '$.binding'), json_object('assignmentId', json_extract(data, '$.taskId')))
WHERE type = 'approval.requested';

UPDATE events SET data = json_patch(json_remove(data, '$.resident'), json_object('agent', json_extract(data, '$.resident')))
WHERE type = 'wake.attempted';

UPDATE events SET type = 'agent.' || substr(type, 10) WHERE type LIKE 'resident.%';

DROP TABLE asked;
