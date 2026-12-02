-- Revert de 0012_grants: devuelve exactamente lo que la migración concedió.
--
-- El down no revoca por lista ni por ALL TABLES: lee migration_grant_audit, que
-- el up llenó sólo con lo que efectivamente agregó (o quitó, en el caso de la
-- escritura de schema_migrations). Así un permiso que ya existía antes de la
-- 0012 queda como estaba, y correr el down dos veces no rompe nada.
--
-- Después borra el libro de la 0012 y la tabla migration_grant_audit que creó el
-- up, para que el esquema vuelva a 0011 tal como estaba, y borra su versión de
-- schema_migrations: un `onda-api migrate` posterior la vuelve a aplicar completa.
--
-- Correr con escritores detenidos (backend-go/POSTGRES-ROLLBACK.md), como todo
-- down. A mano, el rol runtime se pasa igual que en el up:
--   ?options=-c%20onda.app_role%3Donda_app

DO $revert$
DECLARE
    r record;
BEGIN
    IF to_regclass('public.migration_grant_audit') IS NULL THEN
        RAISE NOTICE 'sin migration_grant_audit: 0012_grants.down no tiene nada que revertir';
    ELSE
        FOR r IN SELECT * FROM migration_grant_audit WHERE migration = '0012_grants' LOOP
            IF r.object_kind = 'schema' AND to_regnamespace(r.object_name) IS NOT NULL THEN
                IF r.action = 'grant' THEN
                    EXECUTE format('REVOKE %s ON SCHEMA %I FROM %I', r.privilege, r.object_name, r.app_role);
                ELSE
                    EXECUTE format('GRANT %s ON SCHEMA %I TO %I', r.privilege, r.object_name, r.app_role);
                END IF;
            ELSIF r.object_kind = 'table' AND to_regclass('public.' || r.object_name) IS NOT NULL THEN
                IF r.action = 'grant' THEN
                    EXECUTE format('REVOKE %s ON TABLE public.%I FROM %I', r.privilege, r.object_name, r.app_role);
                ELSE
                    EXECUTE format('GRANT %s ON TABLE public.%I TO %I', r.privilege, r.object_name, r.app_role);
                END IF;
            ELSIF r.object_kind = 'sequence' AND to_regclass('public.' || r.object_name) IS NOT NULL THEN
                IF r.action = 'grant' THEN
                    EXECUTE format('REVOKE %s ON SEQUENCE public.%I FROM %I', r.privilege, r.object_name, r.app_role);
                ELSE
                    EXECUTE format('GRANT %s ON SEQUENCE public.%I TO %I', r.privilege, r.object_name, r.app_role);
                END IF;
            ELSE
                RAISE NOTICE 'objeto % % ya no existe: el down lo saltea', r.object_kind, r.object_name;
            END IF;
        END LOOP;
        DELETE FROM migration_grant_audit WHERE migration = '0012_grants';
        DROP TABLE IF EXISTS migration_grant_audit;
    END IF;
END
$revert$;

DELETE FROM schema_migrations WHERE version='0012_grants';
