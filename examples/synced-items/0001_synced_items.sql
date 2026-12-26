-- Items that a person keeps the same on several devices. docs/SYNC.md explains it.
-- Copy this file, and replace PROJECT with the project's name.

-- Devices compare this value. It changes only after a restore from a backup.
CREATE TABLE app.sync_state (
  id    int PRIMARY KEY DEFAULT 1 CHECK (id = 1),
  epoch uuid NOT NULL DEFAULT gen_random_uuid()
);
INSERT INTO app.sync_state DEFAULT VALUES;
ALTER TABLE app.sync_state ENABLE ROW LEVEL SECURITY;
CREATE POLICY everyone ON app.sync_state FOR SELECT TO gc_PROJECT_api USING (true);
GRANT SELECT ON app.sync_state TO gc_PROJECT_api;

-- The number of each person's last change. No program can read or change it.
CREATE TABLE app.sync_owner (owner text PRIMARY KEY, last bigint NOT NULL);
ALTER TABLE app.sync_owner ENABLE ROW LEVEL SECURITY;

CREATE TABLE app.item (
  id       uuid PRIMARY KEY,
  owner    text NOT NULL DEFAULT current_setting('gc.caller'),
  position bigint NOT NULL,
  deleted  boolean NOT NULL DEFAULT false,
  content  jsonb CHECK (octet_length(content::text) <= 900000),
  CHECK (deleted = (content IS NULL)),
  UNIQUE (owner, position)
);
ALTER TABLE app.item ENABLE ROW LEVEL SECURITY;
CREATE POLICY own_items ON app.item TO gc_PROJECT_api USING (owner = current_setting('gc.caller', true));
-- A device chooses the ID, so that it can repeat a request. DELETE is not granted:
-- a row that disappeared would come back from a device that was offline.
GRANT SELECT (id, position, deleted, content), INSERT (id, content), UPDATE (deleted, content) ON app.item TO gc_PROJECT_api;

-- Gives each change the owner's next number. The number's row stays locked until
-- the change is saved, so nobody can see change 8 before change 7. A sequence
-- could not promise that.
CREATE FUNCTION app.number_item() RETURNS trigger
  LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, pg_temp AS $$
BEGIN
  IF TG_OP = 'UPDATE' AND OLD.deleted THEN
    RAISE EXCEPTION 'a deleted item stays deleted' USING ERRCODE = 'check_violation';
  END IF;
  IF NEW.deleted THEN
    NEW.content := NULL;
  END IF;
  INSERT INTO app.sync_owner AS s (owner, last) VALUES (NEW.owner, 1)
    ON CONFLICT (owner) DO UPDATE SET last = s.last + 1
    RETURNING s.last INTO NEW.position;
  RETURN NEW;
END $$;
CREATE TRIGGER number_item BEFORE INSERT OR UPDATE ON app.item FOR EACH ROW EXECUTE FUNCTION app.number_item();
