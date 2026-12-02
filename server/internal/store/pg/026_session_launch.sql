-- 026 · 세션의 띄운 자리 · 사람이 연 세션 칸 (schema_version 25 → 26). 기존 표에 NULL 칸만 더한다 - 채움이 없고 기존 행은 모두
-- NULL 이다.
--
-- ★ session.launch_rel 은 그 Claude Code 세션을 띄운 폴더(CLAUDE_PROJECT_DIR)를 그 폴더의 저장소 뿌리 기준으로 적은 상대 경로다.
--   '' 가 뿌리(또는 다른 저장소에서 띄움)이고 NULL 이 「모른다」다(옛 클라이언트 · 옛 행 · 관측 실패). 성분 꼴(빈 성분 · 앞뒤 `/` ·
--   제어 문자 없음)을 CHECK 가 마지막으로 막고, `.` · `..` 성분 · 길이 · 깨진 글은 서버의 정규형 검사(judge.CanonicalLaunchRel)가
--   먼저 막는다. 세션 · 모델이 채우는 칸이 아니라 fd 훅이 세션을 열 때 싣는 로컬 관측이다 - 받는 세션 사다리의 라우팅 힌트이지
--   권한 근거가 아니다.
-- ★ session.attended 는 사람이 연 세션인가(훅 환경의 관측)다. 참 · 거짓 · NULL(모른다) 셋이라 boolean 이고 CHECK 가 없다.
-- ★ 두 칸 모두 세션 열기 요청이 **실었을 때만** 덮는다 - 생략(옛 클라이언트 · 프롬프트 훅 · MCP · CLI)은 이미 적힌 관측을 안 지운다.
--   색인이 없다: 읽는 쪽은 받는 곳 행에서 세션 기본키로 잇는다.
--
-- ★ 기존 표에 NULL 칸만 더한 증분이다(pg.NewColumnsOnly - 닫힌 꼴). 그래서 판 범위의 위쪽(pg.ImportCeiling)이 이 판까지 오른다:
--   SQLite 원본에는 이 칸들이 없어 옮긴 원장에서는 모두 NULL 이고, 이관 · 대조는 판 26 대상에서 칸이 증분이 만든 모양 그대로이고
--   모두 NULL 인지를 잰다(store 의 pgOnlyPristine). 내림(store 의 DownSteps)은 칸이 모두 NULL 이고 이 증분이 만들지 않은 것이 칸에
--   걸려 있지 않을 때만 칸을 지우고 판 행을 지운다 - 이 칸은 다음 세션 열기가 다시 채우는 값이지만 닫힌 세션 · 다시 안 여는 세션의
--   관측은 되살릴 길이 없어 값이 있으면 내림이 선다(자동으로 비우지 않는다).
-- ★ 트랜잭션 안에서 소유 역할로 돈다. 문장 꼴은 pg.NewColumnsOnly 가 받는 닫힌 목록 안이어야 한다(그 함수의 ★).

ALTER TABLE session ADD COLUMN launch_rel text
  CONSTRAINT session_launch_rel_shape CHECK (launch_rel IS NULL OR launch_rel ~ '^([^/[:cntrl:]]+(/[^/[:cntrl:]]+)*)?$');

ALTER TABLE session ADD COLUMN attended boolean;
