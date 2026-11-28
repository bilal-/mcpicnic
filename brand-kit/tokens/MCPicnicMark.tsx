import type { SVGProps } from "react";

export interface MCPicnicMarkProps extends SVGProps<SVGSVGElement> {
  /** "light" for parchment/white backgrounds, "dark" for dark surfaces, "mono" for currentColor */
  variant?: "light" | "dark" | "mono";
  size?: number | string;
}

export function MCPicnicMark({
  variant = "light",
  size = 24,
  ...props
}: MCPicnicMarkProps) {
  const ink =
    variant === "mono" ? "currentColor" : variant === "dark" ? "#F2ECE0" : "#1E1D1B";
  const plug = variant === "mono" ? "currentColor" : "#D94126";

  return (
    <svg
      xmlns="http://www.w3.org/2000/svg"
      viewBox="0 0 48 48"
      width={size}
      height={size}
      fill="none"
      aria-hidden={props["aria-label"] ? undefined : true}
      {...props}
    >
      <path
        fill={ink}
        fillRule="evenodd"
        d="M13 4H44V22H13A9 9 0 0 1 13 4ZM13 8.5A4.5 4.5 0 1 0 13 17.5A4.5 4.5 0 1 0 13 8.5Z"
      />
      <path fill={ink} d="M4 26H32.64A10 10 0 0 0 32.64 44H4Z" />
      <circle cx="37" cy="35" r="7" fill={plug} />
    </svg>
  );
}
