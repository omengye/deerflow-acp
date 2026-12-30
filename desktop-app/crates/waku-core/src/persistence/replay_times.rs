//! One-time recovery for desktop imports that used zero for both turn times
//! and the import clock for every message. Never merge or delete a transcript.

use rusqlite::{Connection, Result, params};
use serde_json::Value;
use std::collections::HashMap;

type Exchange = (String, String);
type Times = (u64, u64);

fn exchanges(db: &Connection, session: &str) -> Result<HashMap<String, Exchange>> {
    let mut statement = db.prepare_cached(
        "SELECT turn_id,role,content FROM messages
         WHERE session_id=?1 AND turn_id IS NOT NULL AND role IN ('user','assistant')
         ORDER BY position",
    )?;
    let mut rows = statement.query([session])?;
    let mut exchanges = HashMap::<String, Exchange>::new();
    while let Some(row) = rows.next()? {
        let entry = exchanges.entry(row.get(0)?).or_default();
        let part = if row.get::<_, String>(1)? == "user" {
            &mut entry.0
        } else {
            &mut entry.1
        };
        part.push_str(&row.get::<_, String>(2)?);
    }
    exchanges.retain(|_, (user, reply)| !user.is_empty() && !reply.is_empty());
    Ok(exchanges)
}

fn originals(db: &Connection, id: &str) -> Result<HashMap<Exchange, Option<Times>>> {
    let mut peers = db.prepare_cached(
        "SELECT other.id,d.data FROM sessions current
         JOIN sessions other ON other.project_id=current.project_id
          AND other.deerflow_session_id=current.deerflow_session_id AND other.id<>current.id
         JOIN session_details d ON d.session_id=other.id
         WHERE current.id=?1 AND NOT EXISTS (
           SELECT 1 FROM session_deletions WHERE session_id=other.id)",
    )?;
    let mut rows = peers.query([id])?;
    let mut result = HashMap::<Exchange, Option<Times>>::new();
    while let Some(row) = rows.next()? {
        let Ok(data) = serde_json::from_str::<Value>(&row.get::<_, String>(1)?) else {
            continue;
        };
        let Some(turns) = data["turns"].as_array() else {
            continue;
        };
        let mut texts = exchanges(db, &row.get::<_, String>(0)?)?;
        for turn in turns {
            let (Some(key), Some(start), Some(end)) = (
                turn["id"].as_str(),
                turn["started_at"].as_u64(),
                turn["completed_at"].as_u64(),
            ) else {
                continue;
            };
            if start == 0 || end < start {
                continue;
            }
            if let Some(text) = texts.remove(key) {
                // Repeated identical exchanges at different times are ambiguous.
                result
                    .entry(text)
                    .and_modify(|old| {
                        if *old != Some((start, end)) {
                            *old = None
                        }
                    })
                    .or_insert(Some((start, end)));
            }
        }
    }
    Ok(result)
}

pub(super) fn repair(db: &Connection) -> Result<()> {
    // Only touch DeerFlow's legacy sentinel. Live or partially recorded turns,
    // local edits, transcript blocks and message IDs remain intact.
    let mut query = db.prepare(
        "SELECT s.id FROM sessions s JOIN session_details d ON d.session_id=s.id
         WHERE s.deerflow_session_id IS NOT NULL AND EXISTS (
            SELECT 1 FROM json_each(d.data,'$.turns') t
            WHERE t.type='object' AND json_extract(t.value,'$.started_at')=0
              AND json_extract(t.value,'$.completed_at')=0
         )",
    )?;
    let ids = query
        .query_map([], |row| row.get::<_, String>(0))?
        .collect::<Result<Vec<_>>>()?;
    for id in ids {
        let known = originals(db, &id)?;
        let texts = exchanges(db, &id)?;
        let raw: String = db.query_row(
            "SELECT data FROM session_details WHERE session_id=?1",
            [&id],
            |row| row.get(0),
        )?;
        let Ok(mut data) = serde_json::from_str::<Value>(&raw) else {
            continue;
        };
        let Some(turns) = data["turns"].as_array_mut() else {
            continue;
        };
        let mut counts = HashMap::new();
        for text in texts.values() {
            *counts.entry(text).or_insert(0usize) += 1;
        }
        for turn in turns {
            if turn["started_at"] != 0 || turn["completed_at"] != 0 {
                continue;
            }
            let Some(key) = turn["id"].as_str().map(str::to_owned) else {
                continue;
            };
            let found = texts
                .get(&key)
                .filter(|text| counts.get(*text) == Some(&1))
                .and_then(|text| known.get(text).copied().flatten());
            let (start, end) = found.unwrap_or_default();
            turn["started_at"] = Value::from(start);
            turn["completed_at"] = Value::from(found.map(|(_, end)| end));
            db.execute(
                "UPDATE messages SET created_at=CASE role WHEN 'user' THEN ?3 ELSE ?4 END
                 WHERE session_id=?1 AND turn_id=?2 AND role IN ('user','assistant')",
                params![id, key, start, end],
            )?;
        }
        db.execute(
            "UPDATE session_details SET data=?2 WHERE session_id=?1",
            params![id, data.to_string()],
        )?;
    }
    Ok(())
}

#[test]
fn recover_only_unique_matching_deerflow_exchanges_during_upgrade() {
    use super::{MIGRATIONS, MIGRATIONS_TABLE, apply_migrations};
    use serde_json::json;
    let db = Connection::open_in_memory().unwrap();
    db.execute_batch(MIGRATIONS_TABLE).unwrap();
    for (tag, sql) in MIGRATIONS
        .iter()
        .take_while(|(tag, _)| *tag != "0006_deerflow_session_identity")
    {
        db.execute_batch(sql).unwrap();
        db.execute("INSERT INTO migrations(tag,applied_at) VALUES(?1,0)", [tag])
            .unwrap();
    }
    for (id, project, native, turns) in [
        (
            "original",
            "p",
            "bot",
            vec![("a", 100, 110), ("b", 120, 130), ("b", 140, 150)],
        ),
        (
            "import",
            "p",
            "bot",
            vec![("a", 0, 0), ("b", 0, 0), ("c", 0, 0), ("d", 160, 170)],
        ),
        ("other", "p", "other-bot", vec![("c", 200, 210)]),
        ("elsewhere", "elsewhere", "bot", vec![("c", 220, 230)]),
    ] {
        db.execute(
            "INSERT INTO sessions(id,project_id,title,provider,status,created_at,updated_at)
            VALUES(?1,?2,'test','deerFlow','idle',10,999)",
            params![id, project],
        )
        .unwrap();
        let mut data = json!({"provider_cursor":{"provider":"deerFlow","sessionId":native},"turns":[],"other":"preserved"});
        for (index, (text, start, end)) in turns.iter().enumerate() {
            let turn = format!("turn-{index}");
            data["turns"]
                .as_array_mut()
                .unwrap()
                .push(json!({"id":turn,"started_at":start,"completed_at":end}));
            for (role, body, at) in [("user", *text, *start), ("assistant", "answer", *end)] {
                let created = if at == 0 { 999 } else { at };
                db.execute("INSERT INTO messages(id,session_id,turn_id,position,role,content,created_at,streaming)
                    VALUES(?1,?2,?3,?4,?5,?6,?7,0)",params![format!("{id}-{turn}-{role}"),id,turn,index,role,body,created]).unwrap();
            }
        }
        db.execute(
            "INSERT INTO session_details(session_id,data) VALUES(?1,?2)",
            params![id, data.to_string()],
        )
        .unwrap();
    }
    assert!(apply_migrations(&db).unwrap() > 0);
    assert_eq!(apply_migrations(&db).unwrap(), 0);
    let raw:String=db.query_row("SELECT d.data FROM session_details d JOIN sessions s ON s.id=d.session_id WHERE s.id='import' AND s.deerflow_session_id='bot'",[],|r|r.get(0)).unwrap();
    let data: Value = serde_json::from_str(&raw).unwrap();
    assert_eq!(data["other"], "preserved");
    assert_eq!(data["turns"][0]["started_at"], 100);
    assert_eq!(data["turns"][0]["completed_at"], 110);
    assert!(data["turns"][1]["completed_at"].is_null());
    assert!(data["turns"][2]["completed_at"].is_null());
    assert_eq!(data["turns"][3]["completed_at"], 170);
    let times = db
        .prepare(
            "SELECT created_at FROM messages WHERE session_id='import' ORDER BY position,role DESC",
        )
        .unwrap()
        .query_map([], |r| r.get::<_, i64>(0))
        .unwrap()
        .collect::<Result<Vec<_>>>()
        .unwrap();
    assert_eq!(times, [100, 110, 0, 0, 0, 0, 160, 170]);
}
