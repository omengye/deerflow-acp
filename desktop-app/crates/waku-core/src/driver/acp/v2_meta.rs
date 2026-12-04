use agent_client_protocol::schema::v1::Response;
use agent_client_protocol::{RawJsonRpcMessage as Message, RawJsonRpcParams as Params};
use serde_json::{Map, Value};

const KEYS: [(&str, &str); 2] = [
    ("deerflow", "io.github.omengye.deerflow/extensions"),
    (
        "sealedCredential",
        "io.github.omengye.deerflow/sealedCredential",
    ),
];

pub(super) fn to_wire(message: &mut Message) {
    visit_meta(message, |meta| {
        for (legacy, qualified) in KEYS {
            if let Some(value) = meta.remove(legacy) {
                meta.entry(qualified).or_insert(value);
            }
        }
    });
}

pub(super) fn from_wire(message: &mut Message) {
    visit_meta(message, |meta| {
        for (legacy, qualified) in KEYS {
            if let Some(value) = meta.remove(qualified) {
                meta.insert(legacy.to_owned(), value);
            }
        }
    });
}

// These are ACP metadata locations. Messages, tool input and extension bodies
// can contain arbitrary user JSON that happens to have its own "_meta" keys.
fn visit_meta(message: &mut Message, mut visit: impl FnMut(&mut Map<String, Value>)) {
    let (method, params) = match message {
        Message::Request(r) => (&r.method, &mut r.params),
        Message::Notification(n) => (&n.method, &mut n.params),
        Message::Response(Response::Result { result, .. }) => {
            if let Some(meta) = result.get_mut("_meta").and_then(Value::as_object_mut) {
                visit(meta);
            }
            return;
        }
        Message::Response(Response::Error { .. }) => return,
    };
    let Some(Params::Object(fields)) = params else {
        return;
    };
    if let Some(meta) = fields.get_mut("_meta").and_then(Value::as_object_mut) {
        visit(meta);
    }
    let nested = match method.as_ref() {
        "initialize" => fields.get_mut("capabilities"),
        "session/update" => fields.get_mut("update"),
        _ => None,
    };
    if let Some(meta) = nested
        .and_then(|value| value.get_mut("_meta"))
        .and_then(Value::as_object_mut)
    {
        visit(meta);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn map_payload(map: fn(&mut Message), method: Option<&str>, payload: &mut Value) {
        let (frame, key) = match method {
            Some(name) => (
                json!({"jsonrpc":"2.0","method":name,"id":1,"params":payload}),
                "params",
            ),
            None => (json!({"jsonrpc":"2.0","id":1,"result":payload}), "result"),
        };
        let mut message = serde_json::from_value(frame).unwrap();
        map(&mut message);
        *payload = serde_json::to_value(message).unwrap()[key].take();
    }

    #[test]
    fn extension_keys_round_trip_only_at_acp_metadata_locations() {
        let meta = json!({"deerflow":{"history":true},"other.test/flag":17});
        let wire_meta =
            json!({"io.github.omengye.deerflow/extensions":{"history":true},"other.test/flag":17});
        let credential = json!({"keyId":"fixture","ciphertext":"opaque"});
        let mut initialization = json!({"protocolVersion":2,"capabilities":{"_meta":meta},
            "clientCapabilities":{"_meta":meta}, "_meta":{"sealedCredential":credential}});
        let original = initialization.clone();
        map_payload(to_wire, Some("initialize"), &mut initialization);
        assert_eq!(initialization["capabilities"]["_meta"], wire_meta);
        assert_eq!(initialization["clientCapabilities"]["_meta"], meta);
        assert_eq!(
            initialization["_meta"],
            json!({"io.github.omengye.deerflow/sealedCredential":credential})
        );
        map_payload(from_wire, Some("initialize"), &mut initialization);
        assert_eq!(initialization, original);

        let mut notification = json!({"sessionId":"s","_meta":meta,"update":{
            "sessionUpdate":"tool_call_update","_meta":meta,"rawInput":{"_meta":meta}
        }});
        let original = notification.clone();
        map_payload(to_wire, Some("session/update"), &mut notification);
        assert_eq!(notification["_meta"], wire_meta);
        assert_eq!(notification["update"]["_meta"], wire_meta);
        assert_eq!(notification["update"]["rawInput"]["_meta"], meta);
        map_payload(from_wire, Some("session/update"), &mut notification);
        assert_eq!(notification, original);
        map_payload(to_wire, Some("_extension/custom"), &mut notification);
        assert_eq!(notification["update"]["_meta"], meta);
    }

    #[test]
    fn canonical_wire_values_win_collisions_and_older_bridge_metadata_is_accepted() {
        let both = json!({"_meta":{"deerflow":"legacy","io.github.omengye.deerflow/extensions":"canonical","other.test/flag":false}});
        let mut inbound = both.clone();
        map_payload(from_wire, None, &mut inbound);
        assert_eq!(
            inbound,
            json!({"_meta":{"deerflow":"canonical","other.test/flag":false}})
        );
        let mut outbound = both;
        map_payload(to_wire, None, &mut outbound);
        assert_eq!(
            outbound,
            json!({"_meta":{"io.github.omengye.deerflow/extensions":"canonical","other.test/flag":false}})
        );
        let mut legacy = json!({"_meta":{"deerflow":"only legacy alias"}});
        let old = legacy.clone();
        map_payload(from_wire, None, &mut legacy);
        assert_eq!(legacy, old);
    }
}
