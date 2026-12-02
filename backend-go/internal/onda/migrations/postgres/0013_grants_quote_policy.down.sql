-- Revert de 0013_grants_quote_policy: devuelve exactamente lo que la migración
-- concedió, y nada más.
--
-- Lee migration_grant_audit en vez de revocar por lista, así un UPDATE que ya
-- existía antes de la 0013 queda como estaba y correr el down dos veces no
-- rompe nada. No borra migration_grant_audit: esa tabla la crea y la borra la
-- 0012, y el esquema vuelve a 0012 igual que como estaba.
--
-- Correr con escritores detenidos (backend-go/POSTGRES-ROLLBACK.md). A mano, el
-- rol runtime se pasa igual que en el up:
--   ?options=-c%20onda.app_role%3Donda_app

DO $revert$
DECLARE
    r record;
BEGIN
    IF to_regclass('public.migration_grant_audit') IS NULL THEN
        RAISE NOTICE 'sin migration_grant_audit: 0013_grants_quote_policy.down no tiene nada que revertir';
    ELSE
        FOR r IN SELECT * FROM migration_grant_audit WHERE migration = '0013_grants_quote_policy' LOOP
            IF r.object_kind = 'table' AND to_regclass('public.' || r.object_name) IS NOT NULL THEN
                EXECUTE format('REVOKE %s ON TABLE public.%I FROM %I', r.privilege, r.object_name, r.app_role);
            ELSE
                RAISE NOTICE 'objeto % % ya no existe: el down lo saltea', r.object_kind, r.object_name;
            END IF;
        END LOOP;
        DELETE FROM migration_grant_audit WHERE migration = '0013_grants_quote_policy';
    END IF;
END
$revert$;

DELETE FROM schema_migrations WHERE version='0013_grants_quote_policy';
