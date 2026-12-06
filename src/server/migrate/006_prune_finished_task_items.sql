-- 清理旧版本终态任务遗留的快照；未完成任务明细必须保留用于恢复。
DELETE FROM task_items WHERE task_id IN
    (SELECT id FROM tasks WHERE status IN ('done','failed','stopped','canceled'));
