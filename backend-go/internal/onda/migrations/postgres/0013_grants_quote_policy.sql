-- 0013_grants_quote_policy: el rol de la aplicación puede actualizar quote_policy.
--
-- 0012_grants le dio SELECT e INSERT porque eso era lo que el código hacía
-- cuando se midió la matriz. El camino paper guarda su veredicto con un upsert
-- (INSERT ... ON CONFLICT(quote_id) DO UPDATE), y ese UPDATE implícito necesita
-- el privilegio UPDATE: sin él PostgreSQL responde 42501, el veredicto no queda
-- guardado y el confirm termina en POLICY_UNAVAILABLE, tres capas más arriba del
-- problema real.
--
-- Es una migración nueva y no un cambio en 0012 porque el runner valida
-- checksums: el mismo archivo con dos checksums distintos en dos ambientes es
-- peor que una migración más.
--
-- Misma forma que 0012: condicional, anotada en migration_grant_audit, y el down
-- devuelve exactamente lo que este up concedió. Si el rol de aplicación no
-- existe (devnet, local), no hace nada y lo avisa con un NOTICE.
--
-- Parámetros, ninguno obligatorio:
--   onda.app_role  rol que sirve la aplicación. Default: onda_app. El migrador
--                  lo inyecta desde ONDA_APP_ROLE.
--
-- Revertir: 0013_grants_quote_policy.down.sql.

DO $grants$
DECLARE
    app_role text := coalesce(nullif(current_setting('onda.app_role', true), ''), 'onda_app');
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = app_role) THEN
        RAISE NOTICE 'rol de aplicación % inexistente: 0013_grants_quote_policy no hace nada', app_role;
        RETURN;
    END IF;
    IF to_regclass('public.quote_policy') IS NULL THEN
        RAISE NOTICE 'tabla quote_policy inexistente en esta base: 0013_grants_quote_policy no hace nada';
        RETURN;
    END IF;
    IF NOT has_table_privilege(app_role, 'public.quote_policy', 'UPDATE') THEN
        EXECUTE format('GRANT UPDATE ON TABLE public.quote_policy TO %I', app_role);
        INSERT INTO migration_grant_audit VALUES ('0013_grants_quote_policy', app_role, 'table', 'quote_policy', 'grant', 'UPDATE', now()::text)
        ON CONFLICT DO NOTHING;
    END IF;
END
$grants$;
