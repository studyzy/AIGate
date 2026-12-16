// 本环境 NODE_ENV=production 会加载 React 生产构建，@testing-library/react 的 act 不可用。
// vi.hoisted 先于所有 import 执行，把 React 切到 development 构建；用例结束后还原。
const ORIGINAL_NODE_ENV = vi.hoisted(() => {
  const original = process.env.NODE_ENV;
  process.env.NODE_ENV = "development";
  return original;
});

import { fireEvent, render, screen } from "@testing-library/react";
import { useState, type ReactNode } from "react";
import { afterAll, describe, expect, it, vi } from "vitest";

import { useModalA11y } from "./useModalA11y";

function Modal({
  label,
  onClose,
  children,
}: {
  label: string;
  onClose: () => void;
  children?: ReactNode;
}) {
  const ref = useModalA11y<HTMLDivElement>(true, onClose);
  return (
    <div ref={ref} role="dialog" aria-label={label} tabIndex={-1}>
      {children}
    </div>
  );
}

function NestedModals() {
  const [parentOpen, setParentOpen] = useState(true);
  const [childOpen, setChildOpen] = useState(false);
  return parentOpen ? (
    <Modal label="parent" onClose={() => setParentOpen(false)}>
      {childOpen ? (
        <Modal label="child" onClose={() => setChildOpen(false)} />
      ) : (
        <button type="button" onClick={() => setChildOpen(true)}>open child</button>
      )}
    </Modal>
  ) : null;
}

describe("useModalA11y", () => {
  afterAll(() => {
    process.env.NODE_ENV = ORIGINAL_NODE_ENV;
  });

  it("closes only the top-most modal on Escape", () => {
    render(<NestedModals />);
    expect(screen.getByRole("dialog", { name: "parent" })).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "open child" }));
    expect(screen.getByRole("dialog", { name: "child" })).toBeTruthy();

    fireEvent.keyDown(window, { key: "Escape" });
    expect(screen.queryByRole("dialog", { name: "child" })).toBeNull();
    expect(screen.getByRole("dialog", { name: "parent" })).toBeTruthy();

    fireEvent.keyDown(window, { key: "Escape" });
    expect(screen.queryByRole("dialog", { name: "parent" })).toBeNull();
  });
});
