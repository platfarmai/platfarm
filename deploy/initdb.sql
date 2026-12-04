-- PlatFarm bundled-db 初始化脚本（docker-entrypoint-initdb.d）。
-- 默认采用「单实例单数据库（POSTGRES_DB=pf_auth）+ 每服务独立 PostgreSQL Schema（search_path）」隔离架构：
-- 各服务与插件在启动时由 sdk/go/pform 自动执行 CREATE SCHEMA IF NOT EXISTS "<svc>" 并应用各自迁移，
-- 无需手工预先执行任何 CREATE DATABASE 语句！
SELECT 1;
