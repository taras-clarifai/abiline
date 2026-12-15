CREATE INDEX executions_pending_delivery ON executions (comment_after, sequence) WHERE comment_state = 'pending';
