from sqlalchemy.ext.asyncio import async_sessionmaker, create_async_engine

from app.config import config

# One replica serves every request and background run. A turn takes a connection
# only for its reads and writes, never while it waits for a model or a tool.
engine = create_async_engine(
    config.db_url, pool_size=10, max_overflow=20, pool_pre_ping=True, pool_recycle=3600
)
SessionLocal = async_sessionmaker(engine, expire_on_commit=False)


async def get_session():
    async with SessionLocal() as session:
        yield session
