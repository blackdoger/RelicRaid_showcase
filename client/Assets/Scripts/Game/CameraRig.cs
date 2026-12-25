using UnityEngine;
using UnityEngine.InputSystem;

namespace RelicRaid.Game
{
    // 魂系第三人称镜头：跟着自己的胶囊，鼠标只转镜头、不转角色。
    // 镜头的水平朝向决定 WASD 的"前"是哪个世界方向，Session 直接读 Camera.main.transform 换算。
    [RequireComponent(typeof(Session), typeof(View))]
    public sealed class CameraRig : MonoBehaviour
    {
        [SerializeField] float distance = 8f;
        [SerializeField] float targetHeight = 1.5f;   // 看向胶囊的肩膀附近，胶囊高 2
        [SerializeField] float sensitivity = 0.15f;   // 每像素鼠标位移转多少度
        [SerializeField] float minPitch = 10f;
        [SerializeField] float maxPitch = 60f;

        Session session;
        View view;
        InputAction look;
        float yaw;
        float pitch = 25f;
        bool aimed; // 第一次看到自己时，把镜头转到自己身后（出生时面朝 boss）

        void Awake()
        {
            session = GetComponent<Session>();
            view = GetComponent<View>();
        }

        void Start()
        {
            look = InputSystem.actions.FindAction("Look");
            LockCursor(false);
        }

        // LateUpdate 在所有 Update 之后：View.Update 已经把胶囊放到这一帧的位置，镜头再跟上，不会差一帧抖动。
        void LateUpdate()
        {
            if (session.NeedsLogin)
            {
                LockCursor(false);
                return;
            }
            Keyboard kb = Keyboard.current;
            Mouse mouse = Mouse.current;
            // Esc 放出鼠标（去点 Unity 编辑器），在游戏画面里点一下再锁回来。
            if (kb != null && kb.escapeKey.wasPressedThisFrame)
            {
                LockCursor(false);
            }
            else if (mouse != null && mouse.leftButton.wasPressedThisFrame && Cursor.lockState != CursorLockMode.Locked)
            {
                LockCursor(true);
            }

            Mirror mirror = session.Mirror;
            Camera cam = Camera.main;
            if (cam == null || !mirror.Players.TryGetValue(mirror.MyPlayerId, out PlayerMirror me) ||
                !view.TryGetCapsule(mirror.MyPlayerId, out Transform capsule))
            {
                return; // 还没进房
            }

            if (!aimed)
            {
                // 服务器朝向 (x, y) 对应 Unity 地面 (x, z)；yaw 是绕 Y 轴的角度，0 度朝 +z。
                yaw = Mathf.Atan2(me.Facing.x, me.Facing.y) * Mathf.Rad2Deg;
                aimed = true;
            }
            if (Cursor.lockState == CursorLockMode.Locked)
            {
                Vector2 delta = look.ReadValue<Vector2>();
                yaw += delta.x * sensitivity;
                pitch = Mathf.Clamp(pitch - delta.y * sensitivity, minPitch, maxPitch);
            }

            Vector3 target = capsule.position + Vector3.up * (targetHeight - capsule.position.y);
            Quaternion rot = Quaternion.Euler(pitch, yaw, 0);
            cam.transform.position = target + rot * new Vector3(0, 0, -distance);
            cam.transform.LookAt(target);
        }

        static void LockCursor(bool locked)
        {
            Cursor.lockState = locked ? CursorLockMode.Locked : CursorLockMode.None;
            Cursor.visible = !locked;
        }
    }
}
