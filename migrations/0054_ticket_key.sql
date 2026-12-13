-- Ticket ids a person can say: MMA-1234.
--
-- A ticket has only ever had a uuid, which nobody can read out in a meeting or
-- type into a commit message. This adds the two halves of a readable id: the
-- letters, which belong to the project, and a number that counts up within it.
--
--
-- project.key
--
-- Three to five capital letters (project_key_shape). Unique within the
-- workspace, so MMA-12 names one ticket for everybody who can see it.
--
-- The database holds only part of that uniqueness. A project has no workspace
-- column - it reaches one through its team - so UNIQUE (team_id, key) is what
-- a constraint can say here, and the rest is internal/project's: it is the only
-- writer of this table (sqlguard holds it to that) and it checks the whole
-- workspace under a per-workspace advisory lock before writing a key.
--
-- Nullable on purpose. internal/project.Create always writes one, and the
-- backfill below gives one to every project that exists, so no project made
-- through the service lacks it. NOT NULL would instead break every schema test
-- and fixture that inserts a bare project to hang something else off, for an
-- invariant the single writer already holds.
--
--
-- ticket.number and ticket_counter
--
-- The number is taken from a counter, one row per project, in the transaction
-- that inserts the ticket: internal/ticket adds one to it and keeps the old
-- value. The row lock that takes is what makes two simultaneous creates get
-- different numbers; max(number) + 1 would hand both the same one. A create
-- that rolls back gives its number back, because the counter rolls back with
-- it.
--
-- The counter is its own table rather than a column of project because
-- project has one writer, internal/project, and the thing that counts tickets
-- is internal/ticket - which internal/project cannot be imported by without a
-- cycle through internal/team. A table internal/ticket owns needs neither. A
-- project with no row has made no tickets, and its first takes number 1.
--
-- Numbers are never reused and never change. An archived ticket keeps its
-- number, and nothing moves a ticket between projects.
--
-- UNIQUE (project_id, number) is the backstop. Nullable for the reason key is:
-- fixtures insert tickets directly, and Postgres lets any number of NULLs past
-- a unique constraint.
--
--
-- The backfill
--
-- Keys come from the project's name. Three words or more give their initials,
-- up to five ("Member Mobile App" is MMA); anything shorter gives its first
-- three letters ("Core" is COR), padded with X when the name has fewer than
-- three, and PRJ when it has none. A key already used in the workspace gets a
-- fourth letter, A to Z, and then a fifth. Oldest project first, so the oldest
-- keeps the plain key. internal/project derives the key of a new project the
-- same way; a key can be changed afterwards.
--
-- Tickets are numbered by created_at within their project, oldest first,
-- archived ones included, with id breaking ties - the order 0034 used for
-- position. Each project's counter is then set one past its highest number.

-- +migrate Up

ALTER TABLE project
    ADD COLUMN key text,
    ADD CONSTRAINT project_key_shape CHECK (key ~ '^[A-Z]{3,5}$'),
    ADD CONSTRAINT project_team_key_key UNIQUE (team_id, key);

ALTER TABLE ticket
    ADD COLUMN number integer,
    ADD CONSTRAINT ticket_number_check CHECK (number >= 1),
    ADD CONSTRAINT ticket_project_number_key UNIQUE (project_id, number);

CREATE TABLE ticket_counter (
    project_id  uuid PRIMARY KEY REFERENCES project (id) ON DELETE CASCADE,
    next_number integer NOT NULL CHECK (next_number >= 1)
);

DO $$
DECLARE
    alphabet CONSTANT text := 'ABCDEFGHIJKLMNOPQRSTUVWXYZ';
    pr    record;
    words text[];
    base  text;
    stem  text;
    cand  text;
    n     integer;
    i     integer;
BEGIN
    FOR pr IN
        SELECT p.id, p.name, tm.workspace_id
          FROM project p
          JOIN team tm ON tm.id = p.team_id
         ORDER BY p.created_at, p.id
    LOOP
        words := regexp_split_to_array(
            btrim(regexp_replace(upper(pr.name), '[^A-Z]+', ' ', 'g')), ' ');

        IF array_length(words, 1) >= 3 THEN
            base := '';
            FOR i IN 1..least(array_length(words, 1), 5) LOOP
                base := base || left(words[i], 1);
            END LOOP;
        ELSE
            base := left(array_to_string(words, ''), 3);
        END IF;

        IF base = '' THEN
            base := 'PRJ';
        END IF;
        base := rpad(base, 3, 'X');
        stem := left(base, 3);

        cand := base;
        n := 0;
        WHILE EXISTS (
            SELECT 1 FROM project p2
              JOIN team t2 ON t2.id = p2.team_id
             WHERE t2.workspace_id = pr.workspace_id AND p2.key = cand)
        LOOP
            n := n + 1;
            IF n <= 26 THEN
                cand := stem || substr(alphabet, n, 1);
            ELSIF n <= 26 + 676 THEN
                cand := stem || substr(alphabet, (n - 27) / 26 + 1, 1)
                             || substr(alphabet, (n - 27) % 26 + 1, 1);
            ELSE
                RAISE EXCEPTION 'no free key for project %', pr.id;
            END IF;
        END LOOP;

        UPDATE project SET key = cand WHERE id = pr.id;
    END LOOP;
END
$$;

UPDATE ticket t
   SET number = n.number
  FROM (SELECT id, row_number() OVER (PARTITION BY project_id ORDER BY created_at, id) AS number
          FROM ticket) n
 WHERE n.id = t.id;

INSERT INTO ticket_counter (project_id, next_number)
SELECT project_id, max(number) + 1 FROM ticket GROUP BY project_id;

-- +migrate Down

DROP TABLE ticket_counter;

ALTER TABLE ticket
    DROP CONSTRAINT ticket_project_number_key,
    DROP CONSTRAINT ticket_number_check,
    DROP COLUMN number;

ALTER TABLE project
    DROP CONSTRAINT project_team_key_key,
    DROP CONSTRAINT project_key_shape,
    DROP COLUMN key;
