-- 0012_grants: el rol de la aplicación recibe exactamente lo que la aplicación hace.
--
-- Producción corre las migraciones como dueño de las tablas (ondaadmin) y sirve
-- como otro rol (onda_app). Una migración que crea tablas como el dueño deja al
-- rol de la aplicación sin ningún privilegio sobre ellas: la app arranca y
-- responde 500 (42501) en la primera consulta. Esta migración da la matriz
-- mínima por tabla y por operación, medida contra el código real, más USAGE
-- sobre las secuencias que la app incrementa.
--
-- Nada de GRANT ON ALL TABLES ni de ALTER DEFAULT PRIVILEGES: cada permiso se
-- nombra, así que una tabla nueva no queda abierta por accidente y el diff de
-- esta migración es la lista auditable de lo que el runtime puede tocar.
--
-- Parámetros, ninguno obligatorio:
--   onda.app_role  rol que sirve la aplicación. Default: onda_app. El migrador
--                  lo inyecta desde ONDA_APP_ROLE; a mano se pasa igual:
--                  ?options=-c%20onda.app_role%3Donda_app
--   el dueño       el rol que corre la migración: los GRANT nombran objetos y no
--                  roles de dueño, así que funciona con cualquier dueño.
--
-- Idempotente: cada permiso se concede sólo si el rol todavía no lo tiene, y lo
-- que concede (o revoca) queda anotado en migration_grant_audit para que el down
-- devuelva exactamente eso y no toque permisos preexistentes.
--
-- Si el rol de aplicación no existe (devnet, local), no hace nada y lo avisa con
-- un NOTICE: nunca crea roles.
--
-- Revertir: 0012_grants.down.sql.

DO $grants$
DECLARE
    app_role text := coalesce(nullif(current_setting('onda.app_role', true), ''), 'onda_app');
    grants text[][] := ARRAY[
        ['users', 'SELECT,INSERT,UPDATE,DELETE'],
        ['wallets', 'SELECT,INSERT,UPDATE'],
        ['sessions', 'SELECT,INSERT,UPDATE,DELETE'],
        ['auth_tokens', 'SELECT,INSERT,UPDATE,DELETE'],
        ['login_attempts', 'SELECT,INSERT,DELETE'],
        ['wallet_challenges', 'SELECT,INSERT,UPDATE,DELETE'],
        ['address_book', 'SELECT,INSERT,UPDATE,DELETE'],
        ['transfers', 'SELECT,INSERT,UPDATE'],
        ['deposit_events', 'SELECT,INSERT'],
        ['orders', 'SELECT,INSERT,UPDATE,DELETE'],
        ['executions', 'SELECT,INSERT,UPDATE,DELETE'],
        ['paper_ledger', 'SELECT,INSERT,UPDATE,DELETE'],
        ['confirmations', 'SELECT,INSERT,UPDATE,DELETE'],
        ['quotes', 'SELECT,INSERT,UPDATE'],
        ['audit_log', 'SELECT,INSERT'],
        ['follows', 'SELECT,INSERT,DELETE'],
        ['blocks', 'SELECT,INSERT,DELETE'],
        ['friend_edges', 'SELECT,INSERT,UPDATE,DELETE'],
        ['profiles', 'SELECT,INSERT,UPDATE'],
        ['copy_proposals', 'SELECT,INSERT,UPDATE'],
        ['copy_subscriptions', 'SELECT,INSERT,UPDATE'],
        ['daily_limit_usage', 'SELECT,INSERT,UPDATE'],
        ['asset_catalog', 'SELECT,INSERT'],
        ['quote_policy', 'SELECT,INSERT'],
        ['mcp_tokens', 'SELECT,INSERT,UPDATE,DELETE'],
        ['oauth_clients', 'SELECT,INSERT'],
        ['oauth_codes', 'SELECT,INSERT,UPDATE,DELETE'],
        ['oauth_grants', 'SELECT,INSERT,UPDATE,DELETE'],
        ['oauth_tokens', 'SELECT,INSERT,UPDATE,DELETE'],
        ['demo_users', 'SELECT,INSERT,UPDATE,DELETE'],
        ['paper_plan_offers', 'SELECT,INSERT,UPDATE,DELETE'],
        ['paper_plan_proposals', 'SELECT,INSERT'],
        ['paper_plan_requests', 'SELECT,INSERT'],
        ['paper_plan_revisions', 'SELECT,INSERT,UPDATE']
    ];
    sequence_grants text[] := ARRAY[
        'audit_log_seq_seq', 'confirmations_seq_seq', 'executions_seq_seq',
        'paper_plan_offers_id_seq', 'paper_plan_requests_id_seq', 'paper_plan_revisions_id_seq'
    ];
    i int;
    tbl text;
    priv_list text[];
    p text;
    seq_name text;
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = app_role) THEN
        RAISE NOTICE 'rol de aplicación % inexistente: 0012_grants no hace nada', app_role;
        RETURN;
    END IF;

    CREATE TABLE IF NOT EXISTS migration_grant_audit (
        migration TEXT NOT NULL,
        app_role TEXT NOT NULL,
        object_kind TEXT NOT NULL,
        object_name TEXT NOT NULL,
        action TEXT NOT NULL,
        privilege TEXT NOT NULL,
        created_at TEXT NOT NULL,
        PRIMARY KEY (migration, app_role, object_kind, object_name, action, privilege)
    );
    -- migration_grant_audit no es una tabla de la aplicación: la crea y la lee
    -- sólo el migrador, y el rol runtime no recibe ningún permiso sobre ella a
    -- propósito. Si alguna vez la app la consulta, es un bug, no un GRANT
    -- faltante: pg_grants_test.go falla si el rol runtime puede tocarla.

    IF NOT has_schema_privilege(app_role, 'public', 'USAGE') THEN
        EXECUTE format('GRANT USAGE ON SCHEMA public TO %I', app_role);
        INSERT INTO migration_grant_audit VALUES ('0012_grants', app_role, 'schema', 'public', 'grant', 'USAGE', now()::text)
        ON CONFLICT DO NOTHING;
    END IF;

    FOR i IN 1..array_length(grants, 1) LOOP
        tbl := grants[i][1];
        priv_list := string_to_array(grants[i][2], ',');
        IF to_regclass('public.' || tbl) IS NULL THEN
            RAISE NOTICE 'tabla % inexistente en esta base: 0012_grants la saltea', tbl;
            CONTINUE;
        END IF;
        FOREACH p IN ARRAY priv_list LOOP
            IF NOT has_table_privilege(app_role, 'public.' || tbl, p) THEN
                EXECUTE format('GRANT %s ON TABLE public.%I TO %I', p, tbl, app_role);
                INSERT INTO migration_grant_audit VALUES ('0012_grants', app_role, 'table', tbl, 'grant', p, now()::text)
                ON CONFLICT DO NOTHING;
            END IF;
        END LOOP;
    END LOOP;

    -- schema_migrations es el libro del migrador: la app lo lee y no lo escribe.
    IF NOT has_table_privilege(app_role, 'public.schema_migrations', 'SELECT') THEN
        EXECUTE format('GRANT SELECT ON TABLE public.schema_migrations TO %I', app_role);
        INSERT INTO migration_grant_audit VALUES ('0012_grants', app_role, 'table', 'schema_migrations', 'grant', 'SELECT', now()::text)
        ON CONFLICT DO NOTHING;
    END IF;
    FOREACH p IN ARRAY ARRAY['INSERT', 'UPDATE', 'DELETE', 'TRUNCATE'] LOOP
        IF has_table_privilege(app_role, 'public.schema_migrations', p) THEN
            EXECUTE format('REVOKE %s ON TABLE public.schema_migrations FROM %I', p, app_role);
            INSERT INTO migration_grant_audit VALUES ('0012_grants', app_role, 'table', 'schema_migrations', 'revoke', p, now()::text)
            ON CONFLICT DO NOTHING;
        END IF;
    END LOOP;

    FOREACH seq_name IN ARRAY sequence_grants LOOP
        IF to_regclass('public.' || seq_name) IS NULL THEN
            RAISE NOTICE 'secuencia % inexistente en esta base: 0012_grants la saltea', seq_name;
            CONTINUE;
        END IF;
        IF NOT has_sequence_privilege(app_role, 'public.' || seq_name, 'USAGE') THEN
            EXECUTE format('GRANT USAGE ON SEQUENCE public.%I TO %I', seq_name, app_role);
            INSERT INTO migration_grant_audit VALUES ('0012_grants', app_role, 'sequence', seq_name, 'grant', 'USAGE', now()::text)
            ON CONFLICT DO NOTHING;
        END IF;
    END LOOP;
END
$grants$;
