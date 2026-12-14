-- LFS-86: deleting a project deletes its saved views.
--
-- 0027 made saved_view_project_fkey ON DELETE SET NULL (project_id), so a project's
-- views outlived it as team-wide views. A team-wide view shows whichever project of the
-- team is picked, so after a delete the old name ("Apollo bugs") quietly listed another
-- project's tickets. Nothing told the person the project was gone.
--
-- Will's decision: the views go with the project, every owner's, shared or private. A
-- project view whose project is gone is not a view of anything, the same reading 0027
-- already gave board views (whose board CASCADE reaches them when a project goes).
--
-- So CASCADE, like the project's tickets, epics, sprints, milestones, boards and
-- folders. Same statement, so same transaction as the project delete. Nothing is
-- announced per view: saved views have no realtime events (LAM-86), and project.deleted
-- already tells a client to drop what hung off the project.
--
-- The column list of 0027's SET NULL (project_id) is no longer needed: CASCADE deletes
-- the row rather than nulling a column, so team_id NOT NULL is not in play.
--
-- What this cannot repair: views a project delete already widened before this change
-- have project_id null, exactly like views made team-wide on purpose. Nothing tells the
-- two apart, so both are left alone.
--
-- Down puts SET NULL (project_id) back. It does not bring deleted views back.

-- +migrate Up

ALTER TABLE saved_view DROP CONSTRAINT saved_view_project_fkey;
ALTER TABLE saved_view ADD CONSTRAINT saved_view_project_fkey FOREIGN KEY (project_id, team_id)
    REFERENCES project (id, team_id) ON DELETE CASCADE;

-- +migrate Down

ALTER TABLE saved_view DROP CONSTRAINT saved_view_project_fkey;
ALTER TABLE saved_view ADD CONSTRAINT saved_view_project_fkey FOREIGN KEY (project_id, team_id)
    REFERENCES project (id, team_id) ON DELETE SET NULL (project_id);
