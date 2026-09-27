/**
 * A minimal D1 shim over bun:sqlite, enough to run the broker's queries
 * against a real SQLite engine in tests.
 *
 * Testing against real SQL rather than a hand-written mock is the point: the
 * broker's burn-on-read correctness lives in a single UPDATE ... RETURNING
 * statement, and a mock would just re-encode whatever the test author assumed
 * that statement does.
 */
import { Database } from "bun:sqlite";

class ShimStatement {
  constructor(
    private db: Database,
    private sql: string,
    private args: unknown[] = [],
  ) {}

  bind(...args: unknown[]): ShimStatement {
    return new ShimStatement(this.db, this.sql, args);
  }

  private norm(): unknown[] {
    // bun:sqlite takes Uint8Array for BLOBs but rejects other typed views.
    return this.args.map((a) => (a instanceof Uint8Array ? a : a ?? null));
  }

  async first<T>(): Promise<T | null> {
    const row = this.db.query(this.sql).get(...(this.norm() as never[]));
    return (row as T) ?? null;
  }

  async all<T>(): Promise<{ results: T[] }> {
    return { results: this.db.query(this.sql).all(...(this.norm() as never[])) as T[] };
  }

  async run(): Promise<{ success: boolean }> {
    this.db.query(this.sql).run(...(this.norm() as never[]));
    return { success: true };
  }
}

export class ShimD1 {
  readonly db: Database;

  constructor(schema: string) {
    this.db = new Database(":memory:");
    this.db.exec(schema);
  }

  prepare(sql: string): ShimStatement {
    return new ShimStatement(this.db, sql);
  }

  async batch(stmts: ShimStatement[]): Promise<unknown[]> {
    const out = [];
    for (const s of stmts) out.push(await s.run());
    return out;
  }
}
